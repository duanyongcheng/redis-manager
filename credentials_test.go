package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/egoist/mygo"
	"github.com/redis/go-redis/v9"
)

type fakeSecretStore struct {
	mu          sync.Mutex
	items       map[string][]byte
	getErr      error
	setErr      error
	getCalls    int
	setCalls    int
	deleteCalls int
}

func newFakeSecretStore() *fakeSecretStore {
	return &fakeSecretStore{
		items: make(map[string][]byte),
	}
}

func (f *fakeSecretStore) Get(key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.getErr != nil {
		return nil, f.getErr
	}
	v, ok := f.items[key]
	if !ok {
		return nil, mygo.ErrSecretNotFound
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, nil
}

func (f *fakeSecretStore) Set(key string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCalls++
	if f.setErr != nil {
		return f.setErr
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	f.items[key] = cp
	return nil
}

func (f *fakeSecretStore) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	delete(f.items, key)
	return nil
}

func newTestRedisService(dir string, secrets secretStore) *RedisService {
	svc := NewRedisService()
	svc.configDirFn = func() (string, error) { return dir, nil }
	svc.secrets = secrets
	return svc
}

func TestDefaultLocalCredentialStorageZeroKeychainCalls(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)

	status, err := svc.GetCredentialStorage()
	if err != nil {
		t.Fatalf("GetCredentialStorage: %v", err)
	}
	if status.Mode != CredentialStorageLocal || status.KeychainPending != 0 {
		t.Fatalf("unexpected initial status: %+v", status)
	}

	const rawPassword = "super-secret-redis-pw"
	err = svc.SaveConnection(Connection{
		ID:   "local-1",
		Name: "Local Primary",
		Host: "127.0.0.1",
		Port: 6379,
	}, rawPassword)
	if err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	if secrets.getCalls != 0 || secrets.setCalls != 0 || secrets.deleteCalls != 0 {
		t.Fatalf("expected zero keychain calls in local mode, got get=%d set=%d delete=%d", secrets.getCalls, secrets.setCalls, secrets.deleteCalls)
	}

	keyInfo, err := os.Stat(filepath.Join(dir, "credential.key"))
	if err != nil {
		t.Fatalf("stat credential.key: %v", err)
	}
	if got := keyInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("credential.key perm = %o, want 0600", got)
	}

	connPath := filepath.Join(dir, "connections.json")
	connInfo, err := os.Stat(connPath)
	if err != nil {
		t.Fatalf("stat connections.json: %v", err)
	}
	if got := connInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("connections.json perm = %o, want 0600", got)
	}

	rawJSON, err := os.ReadFile(connPath)
	if err != nil {
		t.Fatalf("read connections.json: %v", err)
	}
	if strings.Contains(string(rawJSON), rawPassword) {
		t.Fatalf("connections.json leaked plaintext password: %s", string(rawJSON))
	}
	if !strings.Contains(string(rawJSON), `"encryptedPassword": "v1:`) {
		t.Fatalf("connections.json missing v1 encryptedPassword: %s", string(rawJSON))
	}

	// Simulate app restart / update: new service instance reads encrypted password without touching keychain.
	restarted := newTestRedisService(dir, secrets)
	if _, err := restarted.ListConnections(); err != nil {
		t.Fatalf("ListConnections after restart: %v", err)
	}
	gotPW, err := restarted.resolvePassword("local-1")
	if err != nil {
		t.Fatalf("resolvePassword after restart: %v", err)
	}
	if gotPW != rawPassword {
		t.Fatalf("resolvePassword = %q, want %q", gotPW, rawPassword)
	}
	if err := restarted.DeleteConnection("local-1"); err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	if secrets.getCalls != 0 || secrets.setCalls != 0 || secrets.deleteCalls != 0 {
		t.Fatalf("expected zero keychain calls across save/restart/delete, got get=%d set=%d delete=%d", secrets.getCalls, secrets.setCalls, secrets.deleteCalls)
	}
}

func TestEditConnectionPreservesEncryptedPasswordWithoutKeychain(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)

	if err := svc.SaveConnection(Connection{
		ID:   "edit-1",
		Name: "Before Edit",
		Host: "127.0.0.1",
		Port: 6379,
	}, "keep-this-secret"); err != nil {
		t.Fatalf("initial SaveConnection: %v", err)
	}

	// Editing host/name with empty password keeps existing encrypted credential.
	if err := svc.SaveConnection(Connection{
		ID:   "edit-1",
		Name: "After Edit",
		Host: "127.0.0.1",
		Port: 6380,
	}, ""); err != nil {
		t.Fatalf("update SaveConnection: %v", err)
	}

	restarted := newTestRedisService(dir, secrets)
	if _, err := restarted.ListConnections(); err != nil {
		t.Fatalf("ListConnections: %v", err)
	}
	pw, err := restarted.resolvePassword("edit-1")
	if err != nil {
		t.Fatalf("resolvePassword: %v", err)
	}
	if pw != "keep-this-secret" {
		t.Fatalf("password = %q, want %q", pw, "keep-this-secret")
	}
	if secrets.getCalls != 0 || secrets.setCalls != 0 || secrets.deleteCalls != 0 {
		t.Fatalf("unexpected keychain calls: %+v", secrets)
	}
}

func TestLegacyPlaintextFallbackUpgradesToEncryptedOnLoad(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()

	legacy := `[{"id":"plain-1","name":"Legacy","host":"127.0.0.1","port":6379,"password":"legacy-plain-pw"}]`
	connPath := filepath.Join(dir, "connections.json")
	if err := os.WriteFile(connPath, []byte(legacy), 0o600); err != nil {
		t.Fatalf("seed legacy connections.json: %v", err)
	}

	svc := newTestRedisService(dir, secrets)
	if _, err := svc.ListConnections(); err != nil {
		t.Fatalf("ListConnections: %v", err)
	}

	rawAfter, err := os.ReadFile(connPath)
	if err != nil {
		t.Fatalf("read upgraded connections.json: %v", err)
	}
	if strings.Contains(string(rawAfter), "legacy-plain-pw") {
		t.Fatalf("expected plaintext password to be scrubbed on load, got: %s", string(rawAfter))
	}

	restarted := newTestRedisService(dir, secrets)
	if _, err := restarted.ListConnections(); err != nil {
		t.Fatalf("ListConnections after restart: %v", err)
	}
	pw, err := restarted.resolvePassword("plain-1")
	if err != nil {
		t.Fatalf("resolvePassword: %v", err)
	}
	if pw != "legacy-plain-pw" {
		t.Fatalf("pw = %q, want %q", pw, "legacy-plain-pw")
	}
	if secrets.getCalls != 0 {
		t.Fatalf("expected 0 keychain calls, got %d", secrets.getCalls)
	}
}

func TestLegacyKeychainConnectionLazyMigrationAndPasswordlessUpgrade(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	secrets.items[passwordSecretKey("legacy-kc")] = []byte("migrated-from-keychain")

	legacy := `[
		{"id":"legacy-kc","name":"Prod","host":"10.0.0.1","port":6379},
		{"id":"legacy-open","name":"Local","host":"127.0.0.1","port":6379}
	]`
	if err := os.WriteFile(filepath.Join(dir, "connections.json"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("seed connections.json: %v", err)
	}

	svc := newTestRedisService(dir, secrets)
	if _, err := svc.ListConnections(); err != nil {
		t.Fatalf("ListConnections: %v", err)
	}

	pw, err := svc.resolvePassword("legacy-kc")
	if err != nil {
		t.Fatalf("resolvePassword(legacy-kc): %v", err)
	}
	if pw != "migrated-from-keychain" {
		t.Fatalf("pw = %q, want %q", pw, "migrated-from-keychain")
	}
	if _, stillInKeychain := secrets.items[passwordSecretKey("legacy-kc")]; stillInKeychain {
		t.Fatalf("expected legacy keychain entry to be deleted after local migration")
	}

	openPW, err := svc.resolvePassword("legacy-open")
	if err != nil {
		t.Fatalf("resolvePassword(legacy-open): %v", err)
	}
	if openPW != "" {
		t.Fatalf("openPW = %q, want empty", openPW)
	}

	// Simulate subsequent app update: a brand-new binary instance must make 0 keychain calls.
	secretsAfterUpdate := newFakeSecretStore()
	secretsAfterUpdate.getErr = errors.New("keychain should not be queried after migration")
	updatedApp := newTestRedisService(dir, secretsAfterUpdate)
	if _, err := updatedApp.ListConnections(); err != nil {
		t.Fatalf("updatedApp.ListConnections: %v", err)
	}
	gotMigrated, err := updatedApp.resolvePassword("legacy-kc")
	if err != nil || gotMigrated != "migrated-from-keychain" {
		t.Fatalf("updatedApp.resolvePassword(legacy-kc) = (%q, %v)", gotMigrated, err)
	}
	gotOpen, err := updatedApp.resolvePassword("legacy-open")
	if err != nil || gotOpen != "" {
		t.Fatalf("updatedApp.resolvePassword(legacy-open) = (%q, %v)", gotOpen, err)
	}
	if secretsAfterUpdate.getCalls != 0 {
		t.Fatalf("expected 0 keychain calls after update, got %d", secretsAfterUpdate.getCalls)
	}
}

func TestDeniedKeychainPromptReportsPendingAndResaveMigrates(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	secrets.items[passwordSecretKey("legacy-denied")] = []byte("old-secret")
	secrets.getErr = errors.New("user canceled authorization")

	legacy := `[{"id":"legacy-denied","name":"Staging","host":"10.0.0.2","port":6379}]`
	if err := os.WriteFile(filepath.Join(dir, "connections.json"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("seed connections.json: %v", err)
	}

	svc := newTestRedisService(dir, secrets)
	if _, err := svc.ListConnections(); err != nil {
		t.Fatalf("ListConnections: %v", err)
	}
	if _, err := svc.resolvePassword("legacy-denied"); err == nil {
		t.Fatalf("expected error when keychain prompt is denied")
	}

	status, err := svc.GetCredentialStorage()
	if err != nil {
		t.Fatalf("GetCredentialStorage: %v", err)
	}
	if status.Mode != CredentialStorageLocal || status.KeychainPending != 1 {
		t.Fatalf("status = %+v, want local with KeychainPending=1", status)
	}

	// Re-saving password in Edit Connection bypasses keychain read and completes migration.
	if err := svc.SaveConnection(Connection{
		ID:   "legacy-denied",
		Name: "Staging",
		Host: "10.0.0.2",
		Port: 6379,
	}, "reentered-secret"); err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	statusAfter, err := svc.GetCredentialStorage()
	if err != nil {
		t.Fatalf("GetCredentialStorage after resave: %v", err)
	}
	if statusAfter.KeychainPending != 0 {
		t.Fatalf("KeychainPending = %d, want 0", statusAfter.KeychainPending)
	}
	if _, exists := secrets.items[passwordSecretKey("legacy-denied")]; exists {
		t.Fatalf("expected stale keychain secret to be cleaned up on resave")
	}
}

func TestSwitchCredentialStorageBothDirectionsAndFailureSafety(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)

	if err := svc.SaveConnection(Connection{ID: "c1", Name: "WithPW", Host: "127.0.0.1", Port: 6379}, "pw-one"); err != nil {
		t.Fatalf("save c1: %v", err)
	}
	if err := svc.SaveConnection(Connection{ID: "c2", Name: "NoPW", Host: "127.0.0.1", Port: 6380}, ""); err != nil {
		t.Fatalf("save c2: %v", err)
	}

	// Simulate keychain write failure first: must keep local mode and preserve encrypted password.
	secrets.setErr = errors.ErrUnsupported
	if _, err := svc.SetCredentialStorage(CredentialStorageKeychain); err == nil {
		t.Fatalf("expected error when keychain Set fails")
	}
	secrets.setErr = nil

	statusStillLocal, _ := svc.GetCredentialStorage()
	if statusStillLocal.Mode != CredentialStorageLocal {
		t.Fatalf("mode changed despite failure: %+v", statusStillLocal)
	}

	// Switch local -> keychain.
	statusKC, err := svc.SetCredentialStorage(CredentialStorageKeychain)
	if err != nil {
		t.Fatalf("SetCredentialStorage(keychain): %v", err)
	}
	if statusKC.Mode != CredentialStorageKeychain || statusKC.KeychainPending != 0 {
		t.Fatalf("unexpected keychain status: %+v", statusKC)
	}
	if got := string(secrets.items[passwordSecretKey("c1")]); got != "pw-one" {
		t.Fatalf("keychain item for c1 = %q, want %q", got, "pw-one")
	}

	var storedRecords []connectionRecord
	rawKC, err := os.ReadFile(filepath.Join(dir, "connections.json"))
	if err != nil {
		t.Fatalf("read connections.json: %v", err)
	}
	if err := json.Unmarshal(rawKC, &storedRecords); err != nil {
		t.Fatalf("unmarshal connections.json: %v", err)
	}
	for _, r := range storedRecords {
		if r.EncryptedPassword != "" || r.Password != "" {
			t.Fatalf("expected no local password fields in keychain mode, got record %+v", r)
		}
	}

	// Restart in keychain mode, then switch keychain -> local.
	restartedKC := newTestRedisService(dir, secrets)
	stReloaded, err := restartedKC.GetCredentialStorage()
	if err != nil || stReloaded.Mode != CredentialStorageKeychain {
		t.Fatalf("reloaded mode = (%+v, %v), want keychain", stReloaded, err)
	}

	stLocal, err := restartedKC.SetCredentialStorage(CredentialStorageLocal)
	if err != nil {
		t.Fatalf("SetCredentialStorage(local): %v", err)
	}
	if stLocal.Mode != CredentialStorageLocal || stLocal.KeychainPending != 0 {
		t.Fatalf("unexpected local status: %+v", stLocal)
	}
	if _, exists := secrets.items[passwordSecretKey("c1")]; exists {
		t.Fatalf("expected keychain item for c1 to be deleted after switching to local")
	}

	// Final restart in local mode: 0 keychain calls needed.
	noKeychain := newFakeSecretStore()
	noKeychain.getErr = errors.New("unexpected keychain access")
	finalSvc := newTestRedisService(dir, noKeychain)
	if _, err := finalSvc.ListConnections(); err != nil {
		t.Fatalf("finalSvc.ListConnections: %v", err)
	}
	pw1, err := finalSvc.resolvePassword("c1")
	if err != nil || pw1 != "pw-one" {
		t.Fatalf("finalSvc.resolvePassword(c1) = (%q, %v)", pw1, err)
	}
	pw2, err := finalSvc.resolvePassword("c2")
	if err != nil || pw2 != "" {
		t.Fatalf("finalSvc.resolvePassword(c2) = (%q, %v)", pw2, err)
	}
}

type credTestRESPServer struct {
	ln       net.Listener
	mu       sync.Mutex
	commands [][]string
	handler  func(args []string) string
}

func startCredTestRESPServer(t *testing.T, handler func(args []string) string) (*credTestRESPServer, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock redis: %v", err)
	}
	srv := &credTestRESPServer{ln: ln, handler: handler}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go srv.serve(conn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return srv, tcpAddr.IP.String(), tcpAddr.Port
}

func (s *credTestRESPServer) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		args, err := readCredTestRESP(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		upper := strings.ToUpper(args[0])
		if upper == "HELLO" {
			_, _ = io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
			continue
		}
		if upper == "CLIENT" && len(args) > 1 && strings.EqualFold(args[1], "SETINFO") {
			_, _ = io.WriteString(conn, "+OK\r\n")
			continue
		}
		s.mu.Lock()
		s.commands = append(s.commands, append([]string(nil), args...))
		s.mu.Unlock()
		reply := "+OK\r\n"
		if s.handler != nil {
			reply = s.handler(args)
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func (s *credTestRESPServer) recordedCommands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.commands))
	for i, c := range s.commands {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func readCredTestRESP(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, nil
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for i := 0; i < count; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if len(hdr) == 0 || hdr[0] != '$' {
			return nil, fmt.Errorf("expected bulk string header, got %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func TestSentinelAuthPersistenceWireAndCleanup(t *testing.T) {
	const (
		masterUser   = "app-user"
		masterPass   = "master-secret-pw"
		sentinelUser = "sentinel-acl"
		sentinelPass = "sentinel-secret-pw"
		masterName   = "prod-master"
	)

	masterSrv, masterHost, masterPort := startCredTestRESPServer(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			if len(args) == 3 && args[1] == masterUser && args[2] == masterPass {
				return "+OK\r\n"
			}
			return "-WRONGPASS invalid master credentials\r\n"
		case "ROLE":
			return "*3\r\n$6\r\nmaster\r\n:0\r\n*0\r\n"
		case "PING":
			return "+PONG\r\n"
		case "INFO":
			info := "# Server\r\nredis_version:7.2.4\r\nredis_mode:standalone\r\n"
			return fmt.Sprintf("$%d\r\n%s\r\n", len(info), info)
		case "CONFIG":
			return "*2\r\n$9\r\ndatabases\r\n$2\r\n16\r\n"
		default:
			return "+OK\r\n"
		}
	})

	sentinelSrv, sentinelHost, sentinelPort := startCredTestRESPServer(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			if len(args) == 3 && args[1] == sentinelUser && args[2] == sentinelPass {
				return "+OK\r\n"
			}
			return "-WRONGPASS invalid sentinel credentials\r\n"
		case "SENTINEL":
			if len(args) >= 3 && strings.EqualFold(args[1], "get-master-addr-by-name") && args[2] == masterName {
				portStr := strconv.Itoa(masterPort)
				return fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(masterHost), masterHost, len(portStr), portStr)
			}
			if len(args) >= 2 && strings.EqualFold(args[1], "sentinels") {
				return "*0\r\n"
			}
			return "$-1\r\n"
		case "PING":
			return "+PONG\r\n"
		default:
			return "+OK\r\n"
		}
	})

	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)
	t.Cleanup(func() { svc.CloseAll() })

	sentinelAddr := net.JoinHostPort(sentinelHost, strconv.Itoa(sentinelPort))
	input := Connection{
		ID:               "sent-1",
		Name:             "Sentinel Prod",
		Host:             sentinelHost,
		Port:             sentinelPort,
		Mode:             "sentinel",
		Username:         masterUser,
		SeedNodes:        sentinelAddr,
		SentinelMaster:   masterName,
		SentinelUsername: sentinelUser,
		SentinelPassword: sentinelPass,
	}

	// 1. TestConnection before saving passes SentinelUsername & SentinelPassword to NewFailoverClient.
	badInput := input
	badInput.SentinelPassword = "wrong-sentinel-pw"
	if res, err := svc.TestConnection(badInput, masterPass); err == nil || res.Status != "error" {
		t.Fatalf("expected TestConnection with wrong SentinelPassword to fail, got (%+v, %v)", res, err)
	}

	testRes, err := svc.TestConnection(input, masterPass)
	if err != nil || testRes.Status != "ok" {
		t.Fatalf("TestConnection(sentinel) = (%+v, %v), want ok", testRes, err)
	}

	var sawSentinelAuth, sawMasterAuth bool
	for _, cmd := range sentinelSrv.recordedCommands() {
		if len(cmd) == 3 && strings.EqualFold(cmd[0], "AUTH") && cmd[1] == sentinelUser && cmd[2] == sentinelPass {
			sawSentinelAuth = true
		}
	}
	for _, cmd := range masterSrv.recordedCommands() {
		if len(cmd) == 3 && strings.EqualFold(cmd[0], "AUTH") && cmd[1] == masterUser && cmd[2] == masterPass {
			sawMasterAuth = true
		}
	}
	if !sawSentinelAuth || !sawMasterAuth {
		t.Fatalf("expected wire AUTH to sentinel (%v) and master (%v); sentinelCmds=%v masterCmds=%v",
			sawSentinelAuth, sawMasterAuth, sentinelSrv.recordedCommands(), masterSrv.recordedCommands())
	}

	// 2. Save in local mode: SentinelPassword must be encrypted on disk and never returned by ListConnections.
	if err := svc.SaveConnection(input, masterPass); err != nil {
		t.Fatalf("SaveConnection(sentinel): %v", err)
	}
	if secrets.getCalls != 0 || secrets.setCalls != 0 || secrets.deleteCalls != 0 {
		t.Fatalf("expected 0 keychain calls in local mode, got get=%d set=%d delete=%d", secrets.getCalls, secrets.setCalls, secrets.deleteCalls)
	}

	listed, err := svc.ListConnections()
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListConnections = (%+v, %v), want 1 item", listed, err)
	}
	if listed[0].SentinelUsername != sentinelUser {
		t.Fatalf("SentinelUsername = %q, want %q", listed[0].SentinelUsername, sentinelUser)
	}
	if listed[0].SentinelPassword != "" {
		t.Fatalf("ListConnections leaked SentinelPassword: %q", listed[0].SentinelPassword)
	}
	if listed[0].CredentialStore != credentialStoreLocal {
		t.Fatalf("CredentialStore = %q, want %q", listed[0].CredentialStore, credentialStoreLocal)
	}

	rawJSON, err := os.ReadFile(filepath.Join(dir, "connections.json"))
	if err != nil {
		t.Fatalf("read connections.json: %v", err)
	}
	if strings.Contains(string(rawJSON), sentinelPass) || strings.Contains(string(rawJSON), masterPass) {
		t.Fatalf("connections.json leaked plaintext password: %s", string(rawJSON))
	}
	if strings.Contains(string(rawJSON), `"sentinelPassword"`) {
		t.Fatalf("connections.json must not contain sentinelPassword field: %s", string(rawJSON))
	}
	if !strings.Contains(string(rawJSON), `"encryptedSentinelPassword": "v1:`) {
		t.Fatalf("connections.json missing encryptedSentinelPassword: %s", string(rawJSON))
	}

	// 3. Edit metadata with empty passwords preserves both encrypted primary and sentinel passwords.
	editInput := listed[0]
	editInput.Name = "Sentinel Prod Renamed"
	if err := svc.SaveConnection(editInput, ""); err != nil {
		t.Fatalf("SaveConnection(edit preserving secrets): %v", err)
	}

	// 4. Restart in local mode: resolveSentinelPassword + CheckConnection + TestConnection(saved ID, blank passwords) + clientFor all work.
	restartedLocal := newTestRedisService(dir, secrets)
	t.Cleanup(func() { restartedLocal.CloseAll() })
	relisted, err := restartedLocal.ListConnections()
	if err != nil || len(relisted) != 1 || relisted[0].SentinelPassword != "" {
		t.Fatalf("restartedLocal.ListConnections = (%+v, %v)", relisted, err)
	}
	gotSentinelPW, err := restartedLocal.resolveSentinelPassword("sent-1")
	if err != nil || gotSentinelPW != sentinelPass {
		t.Fatalf("resolveSentinelPassword(local) = (%q, %v), want %q", gotSentinelPW, err, sentinelPass)
	}
	checkRes, err := restartedLocal.CheckConnection("sent-1")
	if err != nil || checkRes.Status != "ok" {
		t.Fatalf("CheckConnection(sentinel local) = (%+v, %v), want ok", checkRes, err)
	}
	editTestRes, err := restartedLocal.TestConnection(relisted[0], "")
	if err != nil || editTestRes.Status != "ok" {
		t.Fatalf("TestConnection(saved sentinel with blank passwords) = (%+v, %v), want ok", editTestRes, err)
	}
	cli, err := restartedLocal.clientFor("sent-1", 0)
	if err != nil {
		t.Fatalf("clientFor(sentinel): %v", err)
	}
	if err := cli.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("clientFor(sentinel).Ping: %v", err)
	}

	// 5. Switch to keychain mode: both primary and sentinel secrets move to keychain.
	stKC, err := restartedLocal.SetCredentialStorage(CredentialStorageKeychain)
	if err != nil || stKC.Mode != CredentialStorageKeychain || stKC.KeychainPending != 0 {
		t.Fatalf("SetCredentialStorage(keychain) = (%+v, %v)", stKC, err)
	}
	if got := string(secrets.items[passwordSecretKey("sent-1")]); got != masterPass {
		t.Fatalf("keychain primary password = %q, want %q", got, masterPass)
	}
	if got := string(secrets.items[sentinelPasswordSecretKey("sent-1")]); got != sentinelPass {
		t.Fatalf("keychain sentinel password = %q, want %q", got, sentinelPass)
	}
	rawKC, err := os.ReadFile(filepath.Join(dir, "connections.json"))
	if err != nil {
		t.Fatalf("read keychain connections.json: %v", err)
	}
	if strings.Contains(string(rawKC), "encryptedSentinelPassword") || strings.Contains(string(rawKC), sentinelPass) {
		t.Fatalf("expected no local sentinel secret in keychain mode, got: %s", string(rawKC))
	}

	// 6. Restart in keychain mode: resolveSentinelPassword & CheckConnection work; save second conn in keychain mode; DeleteConnection cleans up both keychain keys.
	restartedKC := newTestRedisService(dir, secrets)
	t.Cleanup(func() { restartedKC.CloseAll() })
	if _, err := restartedKC.ListConnections(); err != nil {
		t.Fatalf("restartedKC.ListConnections: %v", err)
	}
	gotSentinelKC, err := restartedKC.resolveSentinelPassword("sent-1")
	if err != nil || gotSentinelKC != sentinelPass {
		t.Fatalf("resolveSentinelPassword(keychain) = (%q, %v), want %q", gotSentinelKC, err, sentinelPass)
	}
	if res, err := restartedKC.CheckConnection("sent-1"); err != nil || res.Status != "ok" {
		t.Fatalf("CheckConnection(sentinel keychain) = (%+v, %v)", res, err)
	}

	// Save a second sentinel connection directly in keychain mode to verify switch back to local too.
	conn2 := input
	conn2.ID = "sent-2"
	conn2.Name = "Sentinel Two"
	conn2.SentinelPassword = "second-sentinel-secret"
	if err := restartedKC.SaveConnection(conn2, "second-master-secret"); err != nil {
		t.Fatalf("SaveConnection(sent-2 in keychain): %v", err)
	}
	if got := string(secrets.items[sentinelPasswordSecretKey("sent-2")]); got != "second-sentinel-secret" {
		t.Fatalf("keychain sent-2 sentinel = %q, want %q", got, "second-sentinel-secret")
	}

	// DeleteConnection removes both primary and sentinel keychain entries for sent-1.
	if err := restartedKC.DeleteConnection("sent-1"); err != nil {
		t.Fatalf("DeleteConnection(sent-1): %v", err)
	}
	if _, exists := secrets.items[passwordSecretKey("sent-1")]; exists {
		t.Fatalf("expected primary keychain entry for sent-1 to be deleted")
	}
	if _, exists := secrets.items[sentinelPasswordSecretKey("sent-1")]; exists {
		t.Fatalf("expected sentinel keychain entry for sent-1 to be deleted")
	}

	// Switching remaining sent-2 back from keychain -> local migrates sentinel secret back and cleans keychain.
	restartedKC2 := newTestRedisService(dir, secrets)
	if stLocal, err := restartedKC2.SetCredentialStorage(CredentialStorageLocal); err != nil || stLocal.Mode != CredentialStorageLocal || stLocal.KeychainPending != 0 {
		t.Fatalf("SetCredentialStorage(local) = (%+v, %v)", stLocal, err)
	}
	if _, exists := secrets.items[sentinelPasswordSecretKey("sent-2")]; exists {
		t.Fatalf("expected sentinel keychain entry for sent-2 to be deleted after switch to local")
	}
	finalSvc := newTestRedisService(dir, newFakeSecretStore())
	if _, err := finalSvc.ListConnections(); err != nil {
		t.Fatalf("finalSvc.ListConnections: %v", err)
	}
	if got, err := finalSvc.resolveSentinelPassword("sent-2"); err != nil || got != "second-sentinel-secret" {
		t.Fatalf("finalSvc.resolveSentinelPassword(sent-2) = (%q, %v)", got, err)
	}
}

func TestNewClusterClientOptions(t *testing.T) {
	rawClient, err := newRedisClient(connectionRecord{
		Connection: Connection{
			Host:          "cluster.internal.example",
			Port:          6379,
			Mode:          "cluster",
			Username:      "cluster-acl",
			TLS:           true,
			TLSSkipVerify: true,
			SeedNodes:     "10.0.0.1:7000, 10.0.0.2:7001\n[2001:db8::3]:7002",
		},
		Password: "cluster-password",
	})
	if err != nil {
		t.Fatalf("newRedisClient(cluster): %v", err)
	}
	defer rawClient.Close()

	cc, ok := rawClient.(*redis.ClusterClient)
	if !ok {
		t.Fatalf("expected *redis.ClusterClient, got %T", rawClient)
	}
	opts := cc.Options()
	wantAddrs := []string{"10.0.0.1:7000", "10.0.0.2:7001", "[2001:db8::3]:7002"}
	if !reflect.DeepEqual(opts.Addrs, wantAddrs) {
		t.Fatalf("ClusterOptions.Addrs = %v, want %v", opts.Addrs, wantAddrs)
	}
	if opts.Username != "cluster-acl" || opts.Password != "cluster-password" {
		t.Fatalf("unexpected cluster auth: user=%q pass=%q", opts.Username, opts.Password)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS12 ||
		opts.TLSConfig.ServerName != "cluster.internal.example" || !opts.TLSConfig.InsecureSkipVerify {
		t.Fatalf("unexpected ClusterOptions.TLSConfig: %+v", opts.TLSConfig)
	}
	if opts.DialTimeout != defaultDialTimeout || opts.ReadTimeout != defaultReadTimeout || opts.WriteTimeout != defaultWriteTimeout {
		t.Fatalf("unexpected ClusterOptions timeouts: dial=%v read=%v write=%v", opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout)
	}

	// When SeedNodes is empty, falls back to Host:Port (including IPv6).
	fallbackClient, err := newRedisClient(connectionRecord{
		Connection: Connection{
			Host: "::1",
			Port: 7000,
			Mode: "cluster",
		},
	})
	if err != nil {
		t.Fatalf("newRedisClient(cluster fallback): %v", err)
	}
	defer fallbackClient.Close()
	fallbackCC := fallbackClient.(*redis.ClusterClient)
	if !reflect.DeepEqual(fallbackCC.Options().Addrs, []string{"[::1]:7000"}) {
		t.Fatalf("fallback ClusterOptions.Addrs = %v, want [[::1]:7000]", fallbackCC.Options().Addrs)
	}
}

func TestEnsureLoadedLegacyPlaintextFailsSafelyWithCorruptedKey(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()

	const originalJSON = `[{"id":"plain-corrupt","name":"Legacy","host":"127.0.0.1","port":6379,"password":"legacy-plain-secret","sentinelPassword":"legacy-sentinel-plain"}]`
	connPath := filepath.Join(dir, "connections.json")
	if err := os.WriteFile(connPath, []byte(originalJSON), 0o600); err != nil {
		t.Fatalf("write connections.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "credential.key"), []byte("corrupted-not-valid-32-byte-key"), 0o600); err != nil {
		t.Fatalf("write corrupted credential.key: %v", err)
	}

	svc := newTestRedisService(dir, secrets)
	if _, err := svc.ListConnections(); err == nil {
		t.Fatalf("expected ListConnections to fail when credential.key is corrupted")
	}

	svc.mu.Lock()
	loaded := svc.loaded
	recCount := len(svc.records)
	pwCount := len(svc.passwords)
	sentinelPWCount := len(svc.sentinelPasswords)
	svc.mu.Unlock()

	if loaded {
		t.Fatalf("expected svc.loaded to remain false on ensureLoaded error")
	}
	if recCount != 0 || pwCount != 0 || sentinelPWCount != 0 {
		t.Fatalf("expected empty in-memory maps on failure, got records=%d passwords=%d sentinelPasswords=%d", recCount, pwCount, sentinelPWCount)
	}

	diskAfter, err := os.ReadFile(connPath)
	if err != nil {
		t.Fatalf("read connections.json after failed load: %v", err)
	}
	if string(diskAfter) != originalJSON {
		t.Fatalf("connections.json should not be rewritten on failed load: got %s", string(diskAfter))
	}

	// Verify keychain mode also never leaves legacy plaintext in s.records or on disk.
	dirKC := t.TempDir()
	secretsKC := newFakeSecretStore()
	if err := os.WriteFile(filepath.Join(dirKC, "preferences.json"), []byte(`{"credentialStorage":"keychain"}`), 0o600); err != nil {
		t.Fatalf("write preferences.json: %v", err)
	}
	connPathKC := filepath.Join(dirKC, "connections.json")
	if err := os.WriteFile(connPathKC, []byte(originalJSON), 0o600); err != nil {
		t.Fatalf("write keychain connections.json: %v", err)
	}
	svcKC := newTestRedisService(dirKC, secretsKC)
	conns, err := svcKC.ListConnections()
	if err != nil || len(conns) != 1 {
		t.Fatalf("svcKC.ListConnections = (%+v, %v)", conns, err)
	}
	if conns[0].SentinelPassword != "" || conns[0].CredentialStore != credentialStoreKeychain {
		t.Fatalf("unexpected migrated keychain connection: %+v", conns[0])
	}
	svcKC.mu.Lock()
	recKC := svcKC.records["plain-corrupt"]
	svcKC.mu.Unlock()
	if recKC.Password != "" || recKC.SentinelPassword != "" {
		t.Fatalf("plaintext credentials must never remain in s.records: %+v", recKC)
	}
	diskKC, err := os.ReadFile(connPathKC)
	if err != nil {
		t.Fatalf("read upgraded keychain connections.json: %v", err)
	}
	if strings.Contains(string(diskKC), "legacy-plain-secret") || strings.Contains(string(diskKC), "legacy-sentinel-plain") {
		t.Fatalf("keychain connections.json leaked plaintext: %s", string(diskKC))
	}
	if got := string(secretsKC.items[passwordSecretKey("plain-corrupt")]); got != "legacy-plain-secret" {
		t.Fatalf("migrated keychain password = %q", got)
	}
	if got := string(secretsKC.items[sentinelPasswordSecretKey("plain-corrupt")]); got != "legacy-sentinel-plain" {
		t.Fatalf("migrated keychain sentinel password = %q", got)
	}
}

func TestSaveConnectionKeychainFailureFallsBackToLocalAndReportsStore(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)

	if _, err := svc.SetCredentialStorage(CredentialStorageKeychain); err != nil {
		t.Fatalf("SetCredentialStorage(keychain): %v", err)
	}

	secrets.setErr = errors.New("keychain unavailable")
	var logBuf bytes.Buffer
	prevWriter := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevWriter) })

	err := svc.SaveConnection(Connection{
		ID:               "kc-fallback",
		Name:             "Keychain Fallback",
		Host:             "127.0.0.1",
		Port:             6379,
		Mode:             "sentinel",
		SentinelMaster:   "mymaster",
		SentinelPassword: "fallback-sentinel-pw",
	}, "fallback-primary-pw")
	if err != nil {
		t.Fatalf("SaveConnection(keychain fallback): %v", err)
	}

	if !strings.Contains(logBuf.String(), "warning:") {
		t.Fatalf("expected warning log on keychain fallback, got %q", logBuf.String())
	}

	conns, err := svc.ListConnections()
	if err != nil || len(conns) != 1 {
		t.Fatalf("ListConnections = (%+v, %v)", conns, err)
	}
	if conns[0].CredentialStore != credentialStoreLocal {
		t.Fatalf("CredentialStore = %q, want %q", conns[0].CredentialStore, credentialStoreLocal)
	}
	if conns[0].SentinelPassword != "" {
		t.Fatalf("ListConnections leaked SentinelPassword: %q", conns[0].SentinelPassword)
	}

	restarted := newTestRedisService(dir, secrets)
	if _, err := restarted.ListConnections(); err != nil {
		t.Fatalf("restarted.ListConnections: %v", err)
	}
	if got, err := restarted.resolvePassword("kc-fallback"); err != nil || got != "fallback-primary-pw" {
		t.Fatalf("resolvePassword after fallback = (%q, %v)", got, err)
	}
	if got, err := restarted.resolveSentinelPassword("kc-fallback"); err != nil || got != "fallback-sentinel-pw" {
		t.Fatalf("resolveSentinelPassword after fallback = (%q, %v)", got, err)
	}
}

func TestSaveConnectionFailureDoesNotPollutePasswordCache(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)
	t.Cleanup(func() { svc.CloseAll() })

	origConn := Connection{
		ID:               "cache-safe",
		Name:             "Original",
		Host:             "127.0.0.1",
		Port:             6379,
		Mode:             "sentinel",
		SentinelMaster:   "mymaster",
		SentinelPassword: "orig-sentinel-pw",
	}
	if err := svc.SaveConnection(origConn, "orig-primary-pw"); err != nil {
		t.Fatalf("initial SaveConnection: %v", err)
	}
	cachedClient, err := svc.clientFor("cache-safe", 0)
	if err != nil {
		t.Fatalf("clientFor: %v", err)
	}

	// Failure path 1: saveLocked fails because configDir points to a regular file (unwritable dir).
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatalf("create blocker file: %v", err)
	}
	svc.configDirFn = func() (string, error) { return blocker, nil }

	updatedConn := origConn
	updatedConn.Name = "Should Not Commit"
	updatedConn.Port = 6380
	updatedConn.SentinelPassword = "bad-new-sentinel-pw"
	if err := svc.SaveConnection(updatedConn, "bad-new-primary-pw"); err == nil {
		t.Fatalf("expected SaveConnection to fail with unwritable config dir")
	}

	// Also ensure a brand-new connection that fails to save is not leaked into maps.
	if err := svc.SaveConnection(Connection{
		ID:               "never-saved",
		Name:             "Never",
		Host:             "127.0.0.1",
		Port:             6379,
		SentinelPassword: "never-sentinel",
	}, "never-primary"); err == nil {
		t.Fatalf("expected new SaveConnection to fail with unwritable config dir")
	}

	svc.mu.Lock()
	pwAfterSaveErr := svc.passwords["cache-safe"]
	spwAfterSaveErr := svc.sentinelPasswords["cache-safe"]
	recAfterSaveErr := svc.records["cache-safe"]
	clientAfterSaveErr := svc.clients[clientKey{id: "cache-safe", db: 0}]
	_, ghostRec := svc.records["never-saved"]
	_, ghostPW := svc.passwords["never-saved"]
	_, ghostSPW := svc.sentinelPasswords["never-saved"]
	svc.mu.Unlock()

	if pwAfterSaveErr != "orig-primary-pw" || spwAfterSaveErr != "orig-sentinel-pw" {
		t.Fatalf("password cache polluted on saveLocked failure: pw=%q spw=%q", pwAfterSaveErr, spwAfterSaveErr)
	}
	if recAfterSaveErr.Name != "Original" || recAfterSaveErr.Port != 6379 {
		t.Fatalf("record was not rolled back on saveLocked failure: %+v", recAfterSaveErr)
	}
	if clientAfterSaveErr != cachedClient {
		t.Fatalf("cached client should remain intact on SaveConnection failure")
	}
	if ghostRec || ghostPW || ghostSPW {
		t.Fatalf("failed new SaveConnection left ghost state: rec=%v pw=%v spw=%v", ghostRec, ghostPW, ghostSPW)
	}

	// Failure path 2: encryption fails due to corrupted credential.key.
	svc.configDirFn = func() (string, error) { return dir, nil }
	if err := os.WriteFile(filepath.Join(dir, "credential.key"), []byte("corrupted-key"), 0o600); err != nil {
		t.Fatalf("corrupt credential.key: %v", err)
	}
	svc.mu.Lock()
	svc.localKey = nil
	svc.mu.Unlock()

	if err := svc.SaveConnection(updatedConn, "corrupted-key-pw"); err == nil {
		t.Fatalf("expected SaveConnection to fail with corrupted credential.key")
	}

	svc.mu.Lock()
	pwAfterEncErr := svc.passwords["cache-safe"]
	spwAfterEncErr := svc.sentinelPasswords["cache-safe"]
	recAfterEncErr := svc.records["cache-safe"]
	svc.mu.Unlock()

	if pwAfterEncErr != "orig-primary-pw" || spwAfterEncErr != "orig-sentinel-pw" || recAfterEncErr.Name != "Original" {
		t.Fatalf("cache/record polluted on encrypt failure: pw=%q spw=%q rec=%+v", pwAfterEncErr, spwAfterEncErr, recAfterEncErr)
	}
}

func TestConcurrentClientForReturnsSingleCachedClient(t *testing.T) {
	dir := t.TempDir()
	secrets := newFakeSecretStore()
	svc := newTestRedisService(dir, secrets)

	if err := svc.SaveConnection(Connection{
		ID:               "race-1",
		Name:             "Race Test",
		Host:             "127.0.0.1",
		Port:             6379,
		Mode:             "standalone",
		SentinelPassword: "unused-sentinel-secret",
	}, "race-secret"); err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}

	restarted := newTestRedisService(dir, secrets)
	t.Cleanup(func() { restarted.CloseAll() })

	const workers = 32
	start := make(chan struct{})
	results := make([]redis.UniversalClient, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = restarted.clientFor("race-1", 0)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d clientFor error: %v", i, errs[i])
		}
		if results[i] == nil {
			t.Fatalf("worker %d returned nil client", i)
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d returned distinct client instance %p != %p", i, results[i], results[0])
		}
	}

	restarted.mu.Lock()
	clientCount := len(restarted.clients)
	orderCount := len(restarted.clientOrder)
	restarted.mu.Unlock()
	if clientCount != 1 || orderCount != 1 {
		t.Fatalf("expected 1 cached client and 1 LRU entry, got clients=%d order=%d", clientCount, orderCount)
	}
}

func TestSplitAddressesEdgeCasesAndCloseAll(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "empty", input: "", want: []string{}},
		{name: "delimiters only", input: " , \t\n\r ,, ", want: []string{}},
		{name: "single trimmed", input: "  127.0.0.1:6379 \r\n", want: []string{"127.0.0.1:6379"}},
		{
			name:  "mixed commas whitespace CRLF IPv6",
			input: ",10.0.0.1:7000,, 10.0.0.2:7001\r\n\t[2001:db8::1]:7002\n10.0.0.3:7003,",
			want:  []string{"10.0.0.1:7000", "10.0.0.2:7001", "[2001:db8::1]:7002", "10.0.0.3:7003"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitAddresses(tc.input)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("splitAddresses(%q) = %#v, want %#v", tc.input, got, tc.want)
			}
		})
	}

	// Verify CloseAll detaches, clears, and closes all cached clients + cluster scan state.
	svc := newTestRedisService(t.TempDir(), newFakeSecretStore())
	if err := svc.SaveConnection(Connection{ID: "a", Name: "A", Host: "127.0.0.1", Port: 6379}, ""); err != nil {
		t.Fatalf("SaveConnection(a): %v", err)
	}
	if err := svc.SaveConnection(Connection{ID: "b", Name: "B", Host: "127.0.0.1", Port: 6380}, ""); err != nil {
		t.Fatalf("SaveConnection(b): %v", err)
	}

	cA0, err := svc.clientFor("a", 0)
	if err != nil {
		t.Fatalf("clientFor(a, 0): %v", err)
	}
	cA1, err := svc.clientFor("a", 1)
	if err != nil {
		t.Fatalf("clientFor(a, 1): %v", err)
	}
	cB0, err := svc.clientFor("b", 0)
	if err != nil {
		t.Fatalf("clientFor(b, 0): %v", err)
	}
	svc.storeClusterScanCursor(clusterScanCursor{connID: "a", db: 0, topology: "127.0.0.1:6379", shardIdx: 0, shardCursor: 12})

	svc.CloseAll()

	svc.mu.Lock()
	remainingClients := len(svc.clients)
	remainingOrder := len(svc.clientOrder)
	remainingScans := len(svc.clusterScans)
	remainingScanOrder := len(svc.scanTokenOrder)
	svc.mu.Unlock()

	if remainingClients != 0 || remainingOrder != 0 || remainingScans != 0 || remainingScanOrder != 0 {
		t.Fatalf("CloseAll left state behind: clients=%d order=%d scans=%d scanOrder=%d",
			remainingClients, remainingOrder, remainingScans, remainingScanOrder)
	}

	for idx, c := range []redis.UniversalClient{cA0, cA1, cB0} {
		if err := c.Ping(context.Background()).Err(); !errors.Is(err, redis.ErrClosed) {
			t.Fatalf("client[%d] expected redis.ErrClosed after CloseAll, got %v", idx, err)
		}
	}

	// Idempotent second call.
	svc.CloseAll()
}
