package cmd

import (
	"sync"
	"testing"
	"time"

	"github.com/wait/wait/compat/nezha/proto"
	"github.com/wait/wait/database/models"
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
