package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/common"
	"github.com/wait/wait/compat/nezha/proto"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/connectionregistry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fakeGrpcStopper struct {
	mu                 sync.Mutex
	gracefulStopCalled bool
	stopCalled         bool
	gracefulBlock      bool
}

func (f *fakeGrpcStopper) GracefulStop() {
	f.mu.Lock()
	f.gracefulStopCalled = true
	f.mu.Unlock()
	if f.gracefulBlock {
		select {}
	}
}

func (f *fakeGrpcStopper) Stop() {
	f.mu.Lock()
	f.stopCalled = true
	f.mu.Unlock()
}

// wasGracefulStopped / wasStopped 以加锁方式读取标志，避免与 GracefulStop/Stop
// 的后台 goroutine 写入产生 data race（CI -race 检测）。
func (f *fakeGrpcStopper) wasGracefulStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gracefulStopCalled
}

func (f *fakeGrpcStopper) wasStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCalled
}

func seedNezhaClient(t *testing.T, db *gorm.DB, uuid, token string) {
	t.Helper()
	if err := db.Create(&models.Client{UUID: uuid, Token: token, Name: "pre-registered"}).Error; err != nil {
		t.Fatalf("failed to seed client: %v", err)
	}
}

// TestUpsertClientFromHostAcceptsPreRegisteredClient 覆盖存量明文 token 的兼容：
// 惰性迁移完成前老数据仍是明文，明文比对必须继续通过。
func TestUpsertClientFromHostAcceptsPreRegisteredClient(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatalf("failed to migrate client model: %v", err)
	}

	originalNezhaDB := nezhaDB
	defer func() { nezhaDB = originalNezhaDB }()
	nezhaDB = func() *gorm.DB { return db }

	seedNezhaClient(t, db, "client-1", "secret-1")

	host := &proto.Host{
		Platform:        "linux",
		PlatformVersion: "6.1",
		Cpu:             []string{"AMD EPYC"},
		Arch:            "amd64",
		MemTotal:        1024,
		SwapTotal:       512,
		DiskTotal:       4096,
		Version:         "1.0.0",
	}

	if err := upsertClientFromHost("client-1", "secret-1", host); err != nil {
		t.Fatalf("expected pre-registered client update to succeed, got %v", err)
	}

	var updated models.Client
	if err := db.Where("uuid = ?", "client-1").First(&updated).Error; err != nil {
		t.Fatalf("failed to query updated client: %v", err)
	}
	if updated.CpuName != "AMD EPYC" || updated.Arch != "amd64" {
		t.Fatalf("expected client fields to be updated, got cpu=%q arch=%q", updated.CpuName, updated.Arch)
	}
}

// TestUpsertClientFromHostAcceptsHashedToken 走真实生产路径：clients.CreateClient
// 落库的是 sha256 哈希（audit-M1），agent 出示明文 secret 也必须认证通过。
func TestUpsertClientFromHostAcceptsHashedToken(t *testing.T) {
	// cmd 包 init 会把 flags.DatabaseFile 默认设为 ./data/wait.db，
	// 改为临时目录，避免测试在工作区落真实 DB 文件。
	oldDatabaseFile := flags.DatabaseFile
	flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	t.Cleanup(func() { flags.DatabaseFile = oldDatabaseFile })

	db := dbcore.GetDBInstance()

	originalNezhaDB := nezhaDB
	defer func() { nezhaDB = originalNezhaDB }()
	nezhaDB = func() *gorm.DB { return db }

	clientUUID, plainToken, err := clients.CreateClient()
	if err != nil {
		t.Fatalf("failed to create client via production path: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Delete(&models.Client{}, "uuid = ?", clientUUID).Error
	})

	// 确认库中存的确实是哈希而非明文（防止测试退化成明文比对）。
	var stored models.Client
	if err := db.Where("uuid = ?", clientUUID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload client: %v", err)
	}
	if stored.Token == plainToken {
		t.Fatal("expected stored token to be hashed, found plaintext")
	}

	host := &proto.Host{
		Platform:        "linux",
		PlatformVersion: "6.1",
		Cpu:             []string{"AMD EPYC"},
		Arch:            "amd64",
		MemTotal:        1024,
		SwapTotal:       512,
		DiskTotal:       4096,
		Version:         "1.0.0",
	}
	if err := upsertClientFromHost(clientUUID, plainToken, host); err != nil {
		t.Fatalf("expected plaintext secret to match hashed token, got %v", err)
	}

	var updated models.Client
	if err := db.Where("uuid = ?", clientUUID).First(&updated).Error; err != nil {
		t.Fatalf("failed to query updated client: %v", err)
	}
	if updated.CpuName != "AMD EPYC" || updated.Arch != "amd64" {
		t.Fatalf("expected client fields to be updated, got cpu=%q arch=%q", updated.CpuName, updated.Arch)
	}
}

func TestUpsertClientFromHostRejectsUnregisteredClient(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatalf("failed to migrate client model: %v", err)
	}

	originalNezhaDB := nezhaDB
	defer func() { nezhaDB = originalNezhaDB }()
	nezhaDB = func() *gorm.DB { return db }

	err = upsertClientFromHost("missing-client", "secret", &proto.Host{Platform: "linux"})
	if err == nil {
		t.Fatal("expected missing pre-registered client to be rejected")
	}
	if err.Error() != "unauthorized: client is not pre-registered" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestUpsertClientFromHostRejectsTokenMismatch(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatalf("failed to migrate client model: %v", err)
	}

	originalNezhaDB := nezhaDB
	defer func() { nezhaDB = originalNezhaDB }()
	nezhaDB = func() *gorm.DB { return db }

	seedNezhaClient(t, db, "client-1", "correct-secret")

	err = upsertClientFromHost("client-1", "wrong-secret", &proto.Host{Platform: "linux"})
	if err == nil {
		t.Fatal("expected token mismatch to be rejected")
	}
	if err.Error() != "unauthorized: token mismatch" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGracefulStopServerWithTimeoutPrefersGracefulStop(t *testing.T) {
	fake := &fakeGrpcStopper{}
	if ok := gracefulStopServerWithTimeout(fake, 100*time.Millisecond); !ok {
		t.Fatal("expected graceful stop to complete")
	}
	if !fake.gracefulStopCalled {
		t.Fatal("expected graceful stop to be called")
	}
	if fake.stopCalled {
		t.Fatal("did not expect forced stop when graceful stop succeeded")
	}
}

func TestGracefulStopServerWithTimeoutFallsBackToStop(t *testing.T) {
	fake := &fakeGrpcStopper{gracefulBlock: true}
	if ok := gracefulStopServerWithTimeout(fake, 20*time.Millisecond); ok {
		t.Fatal("expected graceful stop timeout to trigger fallback")
	}
	if !fake.wasGracefulStopped() {
		t.Fatal("expected graceful stop to be attempted before fallback")
	}
	if !fake.wasStopped() {
		t.Fatal("expected forced stop after graceful timeout")
	}
}

func TestIngestStateRejectsUnregisteredClient(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatalf("failed to migrate client model: %v", err)
	}

	originalNezhaDB := nezhaDB
	defer func() { nezhaDB = originalNezhaDB }()
	nezhaDB = func() *gorm.DB { return db }

	err = ingestState("missing-client", &proto.State{})
	if err == nil {
		t.Fatal("expected ingest state for unregistered client to fail")
	}
	if err.Error() != "unauthorized: client is not pre-registered" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNezhaStateIntegerConversionsRejectOverflow(t *testing.T) {
	if _, err := checkedStateInt64("mem_used", uint64(math.MaxInt64)+1); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected int64 overflow to be rejected, got %v", err)
	}
	if got, err := checkedStateInt64("mem_used", uint64(math.MaxInt64)); err != nil || got != math.MaxInt64 {
		t.Fatalf("expected max int64 to pass, got value=%d err=%v", got, err)
	}
	if _, err := checkedStateInt("process_count", ^uint64(0)); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected int overflow to be rejected, got %v", err)
	}
}

func TestValidateNezhaStateArraysRejectsNonFiniteAndOversizedInput(t *testing.T) {
	if err := validateNezhaStateArrays(&proto.State{Gpu: []float64{math.NaN()}}); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected non-finite GPU value to be rejected, got %v", err)
	}
	if err := validateNezhaStateArrays(&proto.State{Temperatures: make([]*proto.State_SensorTemperature, 257)}); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected oversized temperature array to be rejected, got %v", err)
	}
	if err := validateNezhaStateArrays(&proto.State{Temperatures: []*proto.State_SensorTemperature{nil}}); !errors.Is(err, common.ErrInvalidReport) {
		t.Fatalf("expected nil temperature sensor to be rejected, got %v", err)
	}
}

func TestValidateNezhaCompatListenAddrAllowsLoopbackOnlyByDefault(t *testing.T) {
	cases := []struct {
		addr    string
		wantErr bool
	}{
		{addr: "127.0.0.1:5555", wantErr: false},
		{addr: "[::1]:5555", wantErr: false},
		{addr: "localhost:5555", wantErr: false},
		{addr: ":5555", wantErr: true},
		{addr: "0.0.0.0:5555", wantErr: true},
		{addr: "192.0.2.10:5555", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.addr, func(t *testing.T) {
			err := validateNezhaCompatListenAddr(tc.addr)
			if tc.wantErr && err == nil {
				t.Fatalf("expected %q to be rejected", tc.addr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected %q to be allowed, got %v", tc.addr, err)
			}
		})
	}
}

func TestValidateNezhaCompatListenAddrAllowsExplicitInsecureOverride(t *testing.T) {
	t.Setenv(insecureNezhaCompatBindEnv, "true")

	if err := validateNezhaCompatListenAddr("0.0.0.0:5555"); err != nil {
		t.Fatalf("expected insecure override to allow unspecified bind, got %v", err)
	}
	if err := validateNezhaCompatListenAddr("192.0.2.10:5555"); err != nil {
		t.Fatalf("expected insecure override to allow public bind, got %v", err)
	}
}

// withNezhaMemDB wires a fresh in-memory sqlite Client table into the package-level
// nezhaDB indirection and returns the handle plus a restore func. Keeps each
// validateClientToken / interceptor test hermetic and fast.
func withNezhaMemDB(t *testing.T) (*gorm.DB, func()) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.Client{}); err != nil {
		t.Fatalf("failed to migrate client model: %v", err)
	}
	original := nezhaDB
	nezhaDB = func() *gorm.DB { return db }
	return db, func() { nezhaDB = original }
}

func TestValidateClientTokenAcceptsMatchingSecret(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	seedNezhaClient(t, db, "client-1", "secret-1")

	if err := validateClientToken("client-1", "secret-1"); err != nil {
		t.Fatalf("expected matching secret to pass, got %v", err)
	}
}

func TestValidateClientTokenRejectsUnregistered(t *testing.T) {
	_, restore := withNezhaMemDB(t)
	defer restore()

	err := validateClientToken("missing", "secret")
	if err == nil {
		t.Fatal("expected unregistered client to be rejected")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

func TestValidateClientTokenRejectsMismatchedSecret(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	seedNezhaClient(t, db, "client-1", "correct")

	err := validateClientToken("client-1", "wrong")
	if err == nil {
		t.Fatal("expected mismatched secret to be rejected")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

func TestValidateClientTokenRejectsEmptyStoredToken(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	// 落一条 token 为空的预注册记录，模拟异常数据。
	if err := db.Create(&models.Client{UUID: "client-empty", Token: ""}).Error; err != nil {
		t.Fatalf("failed to seed empty-token client: %v", err)
	}

	err := validateClientToken("client-empty", "anything")
	if err == nil {
		t.Fatal("expected empty stored token to be rejected")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

func TestValidateClientTokenAcceptsHashedToken(t *testing.T) {
	// 走真实生产路径：CreateClient 落 sha256 哈希，agent 出示明文 secret 必须通过。
	oldDatabaseFile := flags.DatabaseFile
	flags.DatabaseFile = filepath.Join(t.TempDir(), "wait.db")
	t.Cleanup(func() { flags.DatabaseFile = oldDatabaseFile })

	db := dbcore.GetDBInstance()
	originalNezhaDB := nezhaDB
	t.Cleanup(func() { nezhaDB = originalNezhaDB })
	nezhaDB = func() *gorm.DB { return db }

	clientUUID, plainToken, err := clients.CreateClient()
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	t.Cleanup(func() { _ = db.Delete(&models.Client{}, "uuid = ?", clientUUID).Error })

	if err := validateClientToken(clientUUID, plainToken); err != nil {
		t.Fatalf("expected hashed-token match to pass, got %v", err)
	}
}

func TestValidateClientTokenRejectsStoredDigest(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()

	const clientUUID = "digest-client"
	const plainToken = "digest-client-secret"
	sum := sha256.Sum256([]byte(plainToken))
	storedDigest := "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])
	if err := db.Create(&models.Client{UUID: clientUUID, Token: storedDigest}).Error; err != nil {
		t.Fatalf("failed to seed digest client: %v", err)
	}

	if err := validateClientToken(clientUUID, plainToken); err != nil {
		t.Fatalf("expected plaintext credential to match digest storage: %v", err)
	}
	err := validateClientToken(clientUUID, storedDigest)
	if err == nil {
		t.Fatal("stored digest authenticated via gRPC (pass-the-hash)")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for stored digest, got %v", err)
	}
}

// TestAuthUnaryInterceptorDeniesMissingMetadata 验证：缺少 client_uuid/client_secret
// 的请求在进入 handler 之前就被拦截，返回 Unauthenticated。
func TestAuthUnaryInterceptorDeniesMissingMetadata(t *testing.T) {
	_, restore := withNezhaMemDB(t)
	defer restore()

	ctx := context.Background()
	handlerCalled := false
	_, err := authUnaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/x"}, func(context.Context, interface{}) (interface{}, error) {
		handlerCalled = true
		return nil, nil
	})
	if handlerCalled {
		t.Fatal("handler must not be called when auth fails")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

// TestAuthUnaryInterceptorDeniesBadToken 验证：凭证齐全但 token 不匹配时仍被拦截。
func TestAuthUnaryInterceptorDeniesBadToken(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	seedNezhaClient(t, db, "client-1", "correct")

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client_uuid", "client-1", "client_secret", "wrong"))
	handlerCalled := false
	_, err := authUnaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/x"}, func(context.Context, interface{}) (interface{}, error) {
		handlerCalled = true
		return nil, nil
	})
	if handlerCalled {
		t.Fatal("handler must not be called when token mismatches")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

// TestAuthUnaryInterceptorPassesAuthIntoContext 验证：校验通过后 handler 的 context
// 里能取到 uuid/secret（即 context 注入生效）。
func TestAuthUnaryInterceptorPassesAuthIntoContext(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	seedNezhaClient(t, db, "client-1", "secret-1")

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client_uuid", "client-1", "client_secret", "secret-1"))
	var gotUUID, gotSecret string
	_, err := authUnaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/x"}, func(hctx context.Context, _ interface{}) (interface{}, error) {
		gotUUID, gotSecret, _ = authFromContext(hctx)
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("expected auth to pass, got %v", err)
	}
	if gotUUID != "client-1" || gotSecret != "secret-1" {
		t.Fatalf("expected injected creds client-1/secret-1, got %q/%q", gotUUID, gotSecret)
	}
}

type revocationTestServerStream struct{ ctx context.Context }

func (s *revocationTestServerStream) SetHeader(metadata.MD) error  { return nil }
func (s *revocationTestServerStream) SendHeader(metadata.MD) error { return nil }
func (s *revocationTestServerStream) SetTrailer(metadata.MD)       {}
func (s *revocationTestServerStream) Context() context.Context     { return s.ctx }
func (s *revocationTestServerStream) SendMsg(interface{}) error    { return nil }
func (s *revocationTestServerStream) RecvMsg(interface{}) error    { return nil }

func TestAuthStreamInterceptorCancelsOnAgentRevocation(t *testing.T) {
	db, restore := withNezhaMemDB(t)
	defer restore()
	seedNezhaClient(t, db, "stream-client", "stream-secret")
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"client_uuid", "stream-client", "client_secret", "stream-secret",
	))
	stream := &revocationTestServerStream{ctx: ctx}
	done := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		done <- authStreamInterceptor(nil, stream, &grpc.StreamServerInfo{FullMethod: "/stream"}, func(_ interface{}, ss grpc.ServerStream) error {
			close(started)
			<-ss.Context().Done()
			return ss.Context().Err()
		})
	}()
	select {
	case <-time.After(time.Second):
		t.Fatal("stream handler did not start")
	case <-started:
	}
	connectionregistry.RevokeAgent("stream-client")
	select {
	case err := <-done:
		if err == nil || err != context.Canceled {
			t.Fatalf("stream interceptor result = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stream handler was not canceled after agent revocation")
	}
}
