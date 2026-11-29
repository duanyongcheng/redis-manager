package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	maxCollectionLoadBytes = maxStringLoadBytes
	collectionChunkSize    = 200
	streamChunkSize        = 100
)

func (s *RedisService) storeClusterScanCursor(cursor clusterScanCursor) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	s.nextScanToken++
	if s.nextScanToken == 0 {
		s.nextScanToken = 1
	}
	token := s.nextScanToken
	for len(s.scanTokenOrder) >= maxClusterScanCursors {
		oldest := s.scanTokenOrder[0]
		s.scanTokenOrder = s.scanTokenOrder[1:]
		delete(s.clusterScans, oldest)
	}
	s.clusterScans[token] = cursor
	s.scanTokenOrder = append(s.scanTokenOrder, token)
	return token
}

func (s *RedisService) lookupClusterScanCursor(connID string, db int, token uint64) (clusterScanCursor, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clusterScans == nil {
		return clusterScanCursor{}, false
	}
	cursor, ok := s.clusterScans[token]
	if !ok || cursor.connID != connID || cursor.db != db {
		return clusterScanCursor{}, false
	}
	return cursor, true
}

func (s *RedisService) effectiveTargetDB(connID string, requestedDB int) int {
	s.mu.Lock()
	record, ok := s.records[connID]
	s.mu.Unlock()
	if !ok {
		return defaultDB
	}
	return resolveTargetDB(record, requestedDB)
}

// ScanKeys reads one Redis SCAN page and enriches every key with metadata.
func (s *RedisService) ScanKeys(connID string, db int, pattern string, cursor uint64, count int) (KeyPage, error) {
	client, err := s.clientFor(connID, db)
	if err != nil {
		return KeyPage{}, err
	}
	if count <= 0 {
		count = defaultScan
	}
	if count > maxScanCount {
		count = maxScanCount
	}
	if strings.TrimSpace(pattern) == "" {
		pattern = "*"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if cc, ok := client.(*redis.ClusterClient); ok {
		return s.scanClusterKeys(ctx, connID, s.effectiveTargetDB(connID, db), cc, pattern, cursor, count)
	}

	keys, next, err := client.Scan(ctx, cursor, pattern, int64(count)).Result()
	if err != nil {
		return KeyPage{}, err
	}
	metaKeys, err := enrichKeyMetadata(ctx, client, keys)
	if err != nil {
		return KeyPage{}, err
	}
	return KeyPage{Cursor: next, Done: next == 0, Keys: metaKeys}, nil
}

func (s *RedisService) scanClusterKeys(
	ctx context.Context,
	connID string,
	db int,
	cc *redis.ClusterClient,
	pattern string,
	cursor uint64,
	count int,
) (KeyPage, error) {
	masters, err := forEachMasterSample(ctx, cc, func(_ context.Context, master *redis.Client) (*redis.Client, error) {
		return master, nil
	}, func(master *redis.Client) string {
		return master.Options().Addr
	})
	if err != nil {
		return KeyPage{}, err
	}
	masterAddrs := make([]string, len(masters))
	for i, master := range masters {
		masterAddrs[i] = master.Options().Addr
	}
	topology := strings.Join(masterAddrs, ",")

	scanFn := func(shardIdx int, shardCursor uint64) ([]string, uint64, error) {
		return masters[shardIdx].Scan(ctx, shardCursor, pattern, int64(count)).Result()
	}
	keys, nextToken, done, err := s.advanceClusterScan(connID, db, topology, len(masters), cursor, scanFn)
	if err != nil {
		return KeyPage{}, err
	}
	metaKeys, err := enrichKeyMetadata(ctx, cc, keys)
	if err != nil {
		return KeyPage{}, err
	}
	return KeyPage{
		Keys:   metaKeys,
		Cursor: nextToken,
		Done:   done,
	}, nil
}

func (s *RedisService) advanceClusterScan(
	connID string,
	db int,
	topology string,
	masterCount int,
	cursor uint64,
	scanShard func(shardIdx int, shardCursor uint64) ([]string, uint64, error),
) ([]string, uint64, bool, error) {
	shardIdx := 0
	var shardCursor uint64
	if cursor > 0 {
		state, ok := s.lookupClusterScanCursor(connID, db, cursor)
		if !ok {
			return nil, 0, false, errors.New("cluster scan cursor expired, please rescan")
		}
		if state.topology != topology || state.shardIdx < 0 || state.shardIdx >= masterCount {
			return nil, 0, false, errors.New("cluster topology changed, please rescan")
		}
		shardIdx = state.shardIdx
		shardCursor = state.shardCursor
	}
	if masterCount == 0 {
		return []string{}, 0, true, nil
	}

	var collected []string
	for shardIdx < masterCount {
		batch, nextShardCursor, err := scanShard(shardIdx, shardCursor)
		if err != nil {
			return nil, 0, false, err
		}
		collected = append(collected, batch...)
		if nextShardCursor != 0 {
			nextToken := s.storeClusterScanCursor(clusterScanCursor{
				connID:      connID,
				db:          db,
				topology:    topology,
				shardIdx:    shardIdx,
				shardCursor: nextShardCursor,
			})
			return collected, nextToken, false, nil
		}
		shardIdx++
		shardCursor = 0
		if shardIdx >= masterCount {
			return collected, 0, true, nil
		}
		if len(collected) > 0 {
			nextToken := s.storeClusterScanCursor(clusterScanCursor{
				connID:      connID,
				db:          db,
				topology:    topology,
				shardIdx:    shardIdx,
				shardCursor: 0,
			})
			return collected, nextToken, false, nil
		}
	}
	return collected, 0, true, nil
}

type keyMetadataCommands struct {
	typ      *redis.StatusCmd
	ttl      *redis.DurationCmd
	size     *redis.IntCmd
	encoding *redis.StringCmd
}

func isFatalPipelineError(err error) bool {
	if err == nil || errors.Is(err, redis.Nil) {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, redis.ErrClosed) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// enrichKeyMetadata batches the per-key lookups so a remote Redis server only
// needs a small number of network round trips for each SCAN page.
func enrichKeyMetadata(ctx context.Context, client redis.UniversalClient, keys []string) ([]KeyMeta, error) {
	result := make([]KeyMeta, 0, len(keys))
	for start := 0; start < len(keys); start += metadataBatchSize {
		end := start + metadataBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		commands := make([]keyMetadataCommands, len(batch))
		_, pipeErr := client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, key := range batch {
				commands[i] = keyMetadataCommands{
					typ:      pipe.Type(ctx, key),
					ttl:      pipe.PTTL(ctx, key),
					size:     pipe.MemoryUsage(ctx, key),
					encoding: pipe.ObjectEncoding(ctx, key),
				}
			}
			return nil
		})
		if isFatalPipelineError(pipeErr) {
			return nil, pipeErr
		}
		var firstTypeErr error
		typeSuccessCount := 0
		for i, key := range batch {
			commandsForKey := commands[i]
			meta := KeyMeta{Key: key, TTLMS: -1}
			if typ, err := commandsForKey.typ.Result(); err == nil {
				meta.Type = typ
				typeSuccessCount++
			} else if firstTypeErr == nil {
				firstTypeErr = err
			}
			if ttl, err := commandsForKey.ttl.Result(); err == nil {
				meta.TTLMS = ttl.Milliseconds()
			}
			if size, err := commandsForKey.size.Result(); err == nil {
				meta.SizeBytes = size
			}
			if encoding, err := commandsForKey.encoding.Result(); err == nil {
				meta.Encoding = encoding
			}
			result = append(result, meta)
		}
		if len(batch) > 0 && typeSuccessCount == 0 {
			if firstTypeErr != nil {
				return nil, firstTypeErr
			}
			if pipeErr != nil {
				return nil, pipeErr
			}
		}
	}
	return result, nil
}

func boundedCap(total int64, limit int) int {
	if total <= 0 {
		return 0
	}
	if total > int64(limit) {
		return limit
	}
	return int(total)
}

// GetValue reads a key and returns a type-specific value representation with
// big-key protection caps.
func (s *RedisService) GetValue(connID string, db int, key string) (RedisValue, error) {
	client, err := s.clientFor(connID, db)
	if err != nil {
		return RedisValue{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var typCmd *redis.StatusCmd
	var ttlCmd *redis.DurationCmd
	var sizeCmd *redis.IntCmd
	var encodingCmd *redis.StringCmd
	_, pipeErr := client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		typCmd = pipe.Type(ctx, key)
		ttlCmd = pipe.PTTL(ctx, key)
		sizeCmd = pipe.MemoryUsage(ctx, key)
		encodingCmd = pipe.ObjectEncoding(ctx, key)
		return nil
	})
	if isFatalPipelineError(pipeErr) {
		return RedisValue{}, pipeErr
	}
	typ, typeErr := typCmd.Result()
	if typeErr != nil {
		return RedisValue{}, typeErr
	}
	value := RedisValue{Key: key, Type: typ, TTLMs: -1}
	if ttl, ttlErr := ttlCmd.Result(); ttlErr == nil {
		value.TTLMs = ttl.Milliseconds()
	}
	if size, sizeErr := sizeCmd.Result(); sizeErr == nil {
		value.SizeBytes = size
	}
	if encoding, encodingErr := encodingCmd.Result(); encodingErr == nil {
		value.Encoding = encoding
	}
	switch typ {
	case "string":
		strLen, lenErr := client.StrLen(ctx, key).Result()
		if lenErr != nil {
			err = lenErr
			break
		}
		value.TotalCount = strLen
		if strLen > maxStringLoadBytes {
			value.StringValue, err = client.GetRange(ctx, key, 0, maxStringLoadBytes-1).Result()
			value.Truncated = true
		} else {
			value.StringValue, err = client.Get(ctx, key).Result()
		}
	case "hash":
		hlen, lenErr := client.HLen(ctx, key).Result()
		if lenErr != nil {
			err = lenErr
			break
		}
		value.TotalCount = hlen
		if hlen <= maxCollectionItems && (value.SizeBytes == 0 || value.SizeBytes <= maxCollectionLoadBytes) {
			all, hErr := client.HGetAll(ctx, key).Result()
			err = hErr
			if err == nil {
				hash := make(map[string]string, boundedCap(int64(len(all)), maxCollectionItems))
				var loadedBytes int64
				budgetExceeded := false
				countExceeded := false
				for k, v := range all {
					if len(hash) >= maxCollectionItems {
						countExceeded = true
						break
					}
					entryBytes := int64(len(k) + len(v))
					if len(hash) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
						budgetExceeded = true
						break
					}
					hash[k] = v
					loadedBytes += entryBytes
				}
				value.Hash = hash
				value.Truncated = budgetExceeded || countExceeded || int64(len(hash)) < hlen
			}
		} else {
			hash := make(map[string]string, boundedCap(hlen, maxCollectionItems))
			var scanCursor uint64
			var loadedBytes int64
			budgetExceeded := false
			countExceeded := false
			for len(hash) < maxCollectionItems {
				pairs, nextCursor, scanErr := client.HScan(ctx, key, scanCursor, "", 500).Result()
				if scanErr != nil {
					err = scanErr
					break
				}
				for i := 0; i+1 < len(pairs); i += 2 {
					field := pairs[i]
					val := pairs[i+1]
					if prev, exists := hash[field]; exists {
						delta := int64(len(val) - len(prev))
						if delta > 0 && len(hash) > 1 && loadedBytes+delta > maxCollectionLoadBytes {
							budgetExceeded = true
							break
						}
						hash[field] = val
						loadedBytes += delta
						continue
					}
					if len(hash) >= maxCollectionItems {
						countExceeded = true
						break
					}
					entryBytes := int64(len(field) + len(val))
					if len(hash) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
						budgetExceeded = true
						break
					}
					hash[field] = val
					loadedBytes += entryBytes
				}
				scanCursor = nextCursor
				if budgetExceeded || countExceeded || scanCursor == 0 {
					break
				}
				if loadedBytes >= maxCollectionLoadBytes {
					budgetExceeded = true
					break
				}
			}
			if err == nil {
				value.Hash = hash
				value.Truncated = budgetExceeded || countExceeded || scanCursor != 0 || int64(len(hash)) < hlen
			}
		}
	case "list":
		llen, lenErr := client.LLen(ctx, key).Result()
		if lenErr != nil {
			err = lenErr
			break
		}
		value.TotalCount = llen
		list := make([]string, 0, boundedCap(llen, maxCollectionItems))
		var offset int64
		var loadedBytes int64
		budgetExceeded := false
		countExceeded := false
		for len(list) < maxCollectionItems {
			remaining := int64(maxCollectionItems - len(list))
			req := int64(collectionChunkSize)
			if remaining < req {
				req = remaining
			}
			batch, lErr := client.LRange(ctx, key, offset, offset+req-1).Result()
			if lErr != nil {
				err = lErr
				break
			}
			if len(batch) == 0 {
				break
			}
			for _, item := range batch {
				if len(list) >= maxCollectionItems {
					countExceeded = true
					break
				}
				entryBytes := int64(len(item))
				if len(list) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
					budgetExceeded = true
					break
				}
				list = append(list, item)
				loadedBytes += entryBytes
			}
			if budgetExceeded || countExceeded || int64(len(batch)) < req {
				break
			}
			offset += int64(len(batch))
			if loadedBytes >= maxCollectionLoadBytes {
				if int64(len(list)) < llen {
					budgetExceeded = true
				}
				break
			}
		}
		if err == nil {
			value.List = list
			value.Truncated = budgetExceeded || countExceeded || llen > int64(len(list))
		}
	case "set":
		scard, cardErr := client.SCard(ctx, key).Result()
		if cardErr != nil {
			err = cardErr
			break
		}
		value.TotalCount = scard
		if scard <= maxCollectionItems && (value.SizeBytes == 0 || value.SizeBytes <= maxCollectionLoadBytes) {
			all, sErr := client.SMembers(ctx, key).Result()
			err = sErr
			if err == nil {
				members := make([]string, 0, boundedCap(int64(len(all)), maxCollectionItems))
				var loadedBytes int64
				budgetExceeded := false
				countExceeded := false
				for _, member := range all {
					if len(members) >= maxCollectionItems {
						countExceeded = true
						break
					}
					entryBytes := int64(len(member))
					if len(members) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
						budgetExceeded = true
						break
					}
					members = append(members, member)
					loadedBytes += entryBytes
				}
				value.Set = members
				value.Truncated = budgetExceeded || countExceeded || int64(len(members)) < scard
			}
		} else {
			capHint := boundedCap(scard, maxCollectionItems)
			seen := make(map[string]struct{}, capHint)
			members := make([]string, 0, capHint)
			var scanCursor uint64
			var loadedBytes int64
			budgetExceeded := false
			countExceeded := false
			for len(members) < maxCollectionItems {
				batch, nextCursor, scanErr := client.SScan(ctx, key, scanCursor, "", 500).Result()
				if scanErr != nil {
					err = scanErr
					break
				}
				for _, member := range batch {
					if _, exists := seen[member]; exists {
						continue
					}
					if len(members) >= maxCollectionItems {
						countExceeded = true
						break
					}
					entryBytes := int64(len(member))
					if len(members) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
						budgetExceeded = true
						break
					}
					seen[member] = struct{}{}
					members = append(members, member)
					loadedBytes += entryBytes
				}
				scanCursor = nextCursor
				if budgetExceeded || countExceeded || scanCursor == 0 {
					break
				}
				if loadedBytes >= maxCollectionLoadBytes {
					budgetExceeded = true
					break
				}
			}
			if err == nil {
				value.Set = members
				value.Truncated = budgetExceeded || countExceeded || scanCursor != 0 || int64(len(members)) < scard
			}
		}
	case "zset":
		zcard, cardErr := client.ZCard(ctx, key).Result()
		if cardErr != nil {
			err = cardErr
			break
		}
		value.TotalCount = zcard
		zset := make([]ZSetEntry, 0, boundedCap(zcard, maxCollectionItems))
		var offset int64
		var loadedBytes int64
		budgetExceeded := false
		countExceeded := false
		for len(zset) < maxCollectionItems {
			remaining := int64(maxCollectionItems - len(zset))
			req := int64(collectionChunkSize)
			if remaining < req {
				req = remaining
			}
			items, zErr := client.ZRangeWithScores(ctx, key, offset, offset+req-1).Result()
			if zErr != nil {
				err = zErr
				break
			}
			if len(items) == 0 {
				break
			}
			for _, item := range items {
				if len(zset) >= maxCollectionItems {
					countExceeded = true
					break
				}
				member := fmt.Sprint(item.Member)
				entryBytes := int64(len(member)) + 16
				if len(zset) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
					budgetExceeded = true
					break
				}
				zset = append(zset, ZSetEntry{Member: member, Score: item.Score})
				loadedBytes += entryBytes
			}
			if budgetExceeded || countExceeded || int64(len(items)) < req {
				break
			}
			offset += int64(len(items))
			if loadedBytes >= maxCollectionLoadBytes {
				if int64(len(zset)) < zcard {
					budgetExceeded = true
				}
				break
			}
		}
		if err == nil {
			value.ZSet = zset
			value.Truncated = budgetExceeded || countExceeded || zcard > int64(len(zset))
		}
	case "stream":
		xlen, lenErr := client.XLen(ctx, key).Result()
		if lenErr != nil {
			err = lenErr
			break
		}
		value.TotalCount = xlen
		stream := make([]StreamEntry, 0, boundedCap(xlen, maxStreamItems))
		startID := "-"
		var loadedBytes int64
		budgetExceeded := false
		countExceeded := false
		for len(stream) < maxStreamItems {
			remaining := int64(maxStreamItems - len(stream))
			req := int64(streamChunkSize)
			if remaining < req {
				req = remaining
			}
			items, xErr := client.XRangeN(ctx, key, startID, "+", req).Result()
			if xErr != nil {
				err = xErr
				break
			}
			if len(items) == 0 {
				break
			}
			lastID := ""
			for _, item := range items {
				if len(stream) >= maxStreamItems {
					countExceeded = true
					break
				}
				fields := make(map[string]string, len(item.Values))
				entryBytes := int64(len(item.ID))
				for field, fieldValue := range item.Values {
					text := fmt.Sprint(fieldValue)
					fields[field] = text
					entryBytes += int64(len(field) + len(text))
				}
				if len(stream) > 0 && loadedBytes+entryBytes > maxCollectionLoadBytes {
					budgetExceeded = true
					break
				}
				stream = append(stream, StreamEntry{ID: item.ID, Values: fields})
				loadedBytes += entryBytes
				lastID = item.ID
			}
			if budgetExceeded || countExceeded || int64(len(items)) < req || lastID == "" {
				break
			}
			if loadedBytes >= maxCollectionLoadBytes {
				if int64(len(stream)) < xlen {
					budgetExceeded = true
				}
				break
			}
			nextStart := "(" + lastID
			if nextStart == startID {
				break
			}
			startID = nextStart
		}
		if err == nil {
			value.Stream = stream
			value.Truncated = budgetExceeded || countExceeded || xlen > int64(len(stream))
		}
	default:
		err = fmt.Errorf("unsupported redis type %q", typ)
	}
	if err != nil {
		return RedisValue{}, err
	}
	return value, nil
}

func (s *RedisService) ensureConnectionWritable(connID string) error {
	readOnly, err := s.isConnectionReadOnly(connID)
	if err != nil {
		return err
	}
	if readOnly {
		return errors.New(readOnlyConnectionErrText)
	}
	return nil
}

func (s *RedisService) withWritableClient(
	connID string,
	db int,
	key string,
	fn func(context.Context, redis.UniversalClient) error,
) error {
	if err := s.ensureConnectionWritable(connID); err != nil {
		return err
	}
	if key == "" {
		return errors.New("key is required")
	}
	client, err := s.clientFor(connID, db)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return fn(ctx, client)
}

// DeleteKey deletes one key after the frontend's confirmation step.
func (s *RedisService) DeleteKey(connID string, db int, key string) error {
	return s.withWritableClient(connID, db, key, func(ctx context.Context, client redis.UniversalClient) error {
		return client.Del(ctx, key).Err()
	})
}

// HashSet sets one field in a hash.
func (s *RedisService) HashSet(connID string, db int, key, field, value string) error {
	return s.withWritableClient(connID, db, key, func(ctx context.Context, client redis.UniversalClient) error {
		if field == "" {
			return errors.New("hash field is required")
		}
		return client.HSet(ctx, key, field, value).Err()
	})
}

// HashDelete deletes one field from a hash.
func (s *RedisService) HashDelete(connID string, db int, key, field string) error {
	return s.withWritableClient(connID, db, key, func(ctx context.Context, client redis.UniversalClient) error {
		if field == "" {
			return errors.New("hash field is required")
		}
		return client.HDel(ctx, key, field).Err()
	})
}

// SetTTL updates or removes expiration on a key.
func (s *RedisService) SetTTL(connID string, db int, key string, ttlSeconds int64) error {
	return s.withWritableClient(connID, db, key, func(ctx context.Context, client redis.UniversalClient) error {
		if ttlSeconds < 0 {
			return client.Persist(ctx, key).Err()
		}
		return client.Expire(ctx, key, time.Duration(ttlSeconds)*time.Second).Err()
	})
}

// SetString sets a string value while preserving any existing TTL.
func (s *RedisService) SetString(connID string, db int, key, value string) error {
	return s.withWritableClient(connID, db, key, func(ctx context.Context, client redis.UniversalClient) error {
		err := client.Set(ctx, key, value, redis.KeepTTL).Err()
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "syntax error") {
			pttl, pttlErr := client.PTTL(ctx, key).Result()
			if pttlErr == nil && pttl > 0 {
				return client.Set(ctx, key, value, pttl).Err()
			}
			return client.Set(ctx, key, value, 0).Err()
		}
		return err
	})
}
