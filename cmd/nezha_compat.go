package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	apiClient "github.com/wait/wait/api/client"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/utils/connectionregistry"
	"github.com/wait/wait/utils/geoip"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/ws"

	"github.com/wait/wait/compat/nezha/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const insecureNezhaCompatBindEnv = "WAIT_NEZHA_COMPAT_ALLOW_INSECURE_BIND"

func allowInsecureNezhaCompatBind() bool {
	value := strings.TrimSpace(os.Getenv(insecureNezhaCompatBindEnv))
	return strings.EqualFold(value, "true") || value == "1"
}

func validateNezhaCompatListenAddr(addr string) error {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return err
	}

	normalizedHost := strings.Trim(strings.TrimSpace(host), "[]")
	if normalizedHost == "" || normalizedHost == "0.0.0.0" || normalizedHost == "::" {
		if allowInsecureNezhaCompatBind() {
			log.Printf("[DANGER] %s=true; allowing plaintext Nezha compat listener on %q", insecureNezhaCompatBindEnv, addr)
			return nil
		}
		return fmt.Errorf("refusing plaintext Nezha compat listener on %q; bind to 127.0.0.1/::1 or set %s=true", addr, insecureNezhaCompatBindEnv)
	}
	if strings.EqualFold(normalizedHost, "localhost") {
		return nil
	}
	if ip := net.ParseIP(normalizedHost); ip != nil && ip.IsLoopback() {
		return nil
	}
	if allowInsecureNezhaCompatBind() {
		log.Printf("[DANGER] %s=true; allowing plaintext Nezha compat listener on %q", insecureNezhaCompatBindEnv, addr)
		return nil
	}
	return fmt.Errorf("refusing plaintext Nezha compat listener on non-loopback host %q; bind to 127.0.0.1/::1 or set %s=true", host, insecureNezhaCompatBindEnv)
}

// [Deprecated] Use StartNezhaCompat instead.
func StartNezhaCompatServer(addr string) error {
	if err := validateNezhaCompatListenAddr(addr); err != nil {
		return err
	}
	boot := uint64(time.Now().Unix())
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &nezhaCompatServer{bootTime: boot}

	// Enable gRPC keepalive to tolerate long-idle streams.
	// Auth is enforced once in the interceptors below (see authUnaryInterceptor /
	// authStreamInterceptor) so every method — including future implementations
	// of IOStream — is gated, not just the ones that remember to call getAuth.
	gs := grpc.NewServer(
		grpc.UnaryInterceptor(authUnaryInterceptor),
		grpc.StreamInterceptor(authStreamInterceptor),
		// Keepalive: allow client pings and keep connections stable without app traffic
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    2 * time.Minute,
			Timeout: 20 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             20 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	proto.RegisterNezhaServiceServer(gs, srv)
	log.Printf("Nezha compat gRPC listening on %s", addr)
	return gs.Serve(lis)
}

// ---- Manual start/stop support ----
var (
	nezhaSrv   *grpc.Server
	nezhaLis   net.Listener
	nezhaOnceM sync.Mutex
	nezhaDB    = func() *gorm.DB {
		return dbcore.GetDBInstance()
	}
)

// StartNezhaCompat starts the Nezha compatible gRPC server asynchronously.
// Returns error if already started.
func StartNezhaCompat(addr string) error {
	nezhaOnceM.Lock()
	defer nezhaOnceM.Unlock()
	if nezhaSrv != nil {
		return errors.New("nezha compat server already started")
	}
	if err := validateNezhaCompatListenAddr(addr); err != nil {
		return err
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	boot := uint64(time.Now().Unix())
	sImpl := &nezhaCompatServer{bootTime: boot}

	gs := grpc.NewServer(
		grpc.UnaryInterceptor(authUnaryInterceptor),
		grpc.StreamInterceptor(authStreamInterceptor),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 2 * time.Minute, Timeout: 20 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 20 * time.Second, PermitWithoutStream: true}),
	)
	proto.RegisterNezhaServiceServer(gs, sImpl)
	nezhaSrv = gs
	nezhaLis = lis
	go func() {
		if err := gs.Serve(lis); err != nil {
			log.Printf("Nezha compat gRPC server stopped: %v", err)
		}
	}()
	log.Printf("Nezha compat gRPC started on %s", addr)
	return nil
}

type grpcStopper interface {
	GracefulStop()
	Stop()
}

func gracefulStopServerWithTimeout(server grpcStopper, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		server.Stop()
		return false
	}
}

// StopNezhaCompat stops the server if running.
func StopNezhaCompat() error {
	nezhaOnceM.Lock()
	if nezhaSrv == nil {
		nezhaOnceM.Unlock()
		return errors.New("nezha compat server not running")
	}
	server := nezhaSrv
	listener := nezhaLis
	nezhaSrv = nil
	nezhaLis = nil
	nezhaOnceM.Unlock()

	if listener != nil {
		_ = listener.Close()
	}
	if !gracefulStopServerWithTimeout(server, 10*time.Second) {
		log.Printf("Nezha compat gRPC graceful stop timed out, forced stop applied")
	}
	log.Printf("Nezha compat gRPC stopped")
	return nil
}

type nezhaCompatServer struct {
	proto.UnimplementedNezhaServiceServer
	bootTime uint64
}

// authentication helpers
func getAuth(ctx context.Context) (uuid string, secret string, err error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", "", errors.New("missing metadata")
	}
	getFirst := func(key string) string {
		vals := md.Get(key)
		if len(vals) > 0 {
			return vals[0]
		}
		return ""
	}
	uuid = getFirst("client_uuid")
	secret = getFirst("client_secret")
	if uuid == "" || secret == "" {
		return "", "", errors.New("unauthorized: missing client_uuid/client_secret")
	}
	return uuid, secret, nil
}

// validateClientToken confirms the caller's (uuid, secret) maps to a
// pre-registered client whose stored token matches the supplied secret.
// This is the full auth check (credential presence + token match) that every
// gRPC method must pass before its handler runs.
func validateClientToken(uuid, secret string) error {
	db := nezhaDB()
	if db == nil {
		return status.Error(codes.Unavailable, "database not initialized")
	}
	var exist models.Client
	if err := db.Where("uuid = ?", uuid).First(&exist).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return status.Error(codes.Unauthenticated, "client is not pre-registered")
		}
		return status.Error(codes.Internal, err.Error())
	}
	if strings.TrimSpace(exist.Token) == "" {
		return status.Error(codes.Unauthenticated, "pre-registered client token is empty")
	}
	// token 以 sha256 哈希存储（audit-M1），比对时同时接受哈希形式和存量明文形式。
	if !clients.TokenMatches(exist.Token, secret) {
		return status.Error(codes.Unauthenticated, "token mismatch")
	}
	return nil
}

// authCtxKey carries the authenticated (uuid, secret) from the interceptor
// into handlers, so they no longer need to call getAuth themselves.
type authCtxKey struct{}

func withAuth(ctx context.Context, uuid, secret string) context.Context {
	return context.WithValue(ctx, authCtxKey{}, [2]string{uuid, secret})
}

// authFromContext returns the (uuid, secret) injected by the auth interceptor.
// ok is false if the context was not produced by the interceptor (programmer error).
func authFromContext(ctx context.Context) (uuid, secret string, ok bool) {
	v, _ := ctx.Value(authCtxKey{}).([2]string)
	return v[0], v[1], v[0] != ""
}

// authUnaryInterceptor authenticates every unary RPC once, up front, and
// injects the validated credentials into the handler's context.
func authUnaryInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	uuid, secret, err := getAuth(ctx)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	if err := validateClientToken(uuid, secret); err != nil {
		return nil, err
	}
	return handler(withAuth(ctx, uuid, secret), req)
}

// authStreamInterceptor authenticates every streaming RPC once, up front.
func authStreamInterceptor(srvIface interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx := ss.Context()
	uuid, secret, err := getAuth(ctx)
	if err != nil {
		return status.Error(codes.Unauthenticated, err.Error())
	}
	if err := validateClientToken(uuid, secret); err != nil {
		return err
	}
	streamCtx, cancel := context.WithCancel(withAuth(ctx, uuid, secret))
	releaseRevocation := connectionregistry.RegisterAgent(uuid, cancel)
	defer func() {
		releaseRevocation()
		cancel()
	}()
	return handler(srvIface, &authedServerStream{ServerStream: ss, ctx: streamCtx})
}

// authedServerStream wraps a grpc.ServerStream so that Context() returns the
// auth-injected context set by the stream interceptor.
type authedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authedServerStream) Context() context.Context { return s.ctx }

// ReportSystemInfo: upsert static host info
func (s *nezhaCompatServer) ReportSystemInfo(ctx context.Context, host *proto.Host) (*proto.Receipt, error) {
	uuid, secret, _ := authFromContext(ctx)
	if err := upsertClientFromHost(uuid, secret, host); err != nil {
		return nil, err
	}
	return &proto.Receipt{Proced: true}, nil
}

// ReportSystemInfo2: same as above but returns dashboard boot time
func (s *nezhaCompatServer) ReportSystemInfo2(ctx context.Context, host *proto.Host) (*proto.Uint64Receipt, error) {
	uuid, secret, _ := authFromContext(ctx)
	if err := upsertClientFromHost(uuid, secret, host); err != nil {
		return nil, err
	}
	return &proto.Uint64Receipt{Data: s.bootTime}, nil
}

// ReportSystemState: ingest time-series records
func (s *nezhaCompatServer) ReportSystemState(stream proto.NezhaService_ReportSystemStateServer) error {
	ctx := stream.Context()
	uuid, _, _ := authFromContext(ctx)
	// presence start
	connID := time.Now().UnixNano()
	ws.SetPresence(uuid, connID, true)
	go notifier.OnlineNotification(uuid, connID)
	defer func() {
		ws.SetPresence(uuid, connID, false)
		notifier.OfflineNotification(uuid, connID)
	}()
	for {
		type recvResult struct {
			state *proto.State
			err   error
		}
		recvCh := make(chan recvResult, 1)
		go func() {
			state, err := stream.Recv()
			recvCh <- recvResult{state: state, err: err}
		}()

		var st *proto.State
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result := <-recvCh:
			st, err = result.state, result.err
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// refresh presence TTL on every frame
		ws.KeepAlivePresence(uuid, connID, 30*time.Second)
		if err := ingestState(uuid, st); err != nil {
			log.Printf("Nezha ingest state error: %v", err)
			switch {
			case errors.Is(err, apiClient.ErrReportQuotaExceeded):
				return status.Error(codes.ResourceExhausted, "client report quota exceeded")
			case errors.Is(err, common.ErrInvalidReport):
				return status.Error(codes.InvalidArgument, "invalid client report")
			}
		}
		if err := stream.Send(&proto.Receipt{Proced: true}); err != nil {
			return err
		}
	}
}

// RequestTask: do not dispatch tasks, just drain results to avoid Unimplemented
func (s *nezhaCompatServer) RequestTask(stream proto.NezhaService_RequestTaskServer) error {
	ctx := stream.Context()
	uuid, _, _ := authFromContext(ctx)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	connID := time.Now().UnixNano()
	ws.SetPresence(uuid, connID, true)
	defer ws.SetPresence(uuid, connID, false)
	// receive results in background
	recvErr := make(chan error, 1)
	go func() {
		for {
			_, rerr := stream.Recv()
			if rerr == io.EOF {
				recvErr <- nil
				return
			}
			if rerr != nil {
				recvErr <- rerr
				return
			}
			// refresh presence TTL when result received
			ws.KeepAlivePresence(uuid, connID, 30*time.Second)
		}
	}()
	// send heartbeat tasks periodically
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			return err
		case <-ticker.C:
			if err := stream.Send(&proto.Task{}); err != nil {
				return err
			}
		}
	}
}

// Unimplemented methods intentionally left as default (IOStream, ReportGeoIP)

// upsertClientFromHost maps Host into models.Client and updates pre-registered client by UUID
func upsertClientFromHost(uuid, secret string, h *proto.Host) error {
	db := nezhaDB()
	if db == nil {
		return errors.New("database not initialized")
	}

	var exist models.Client
	if err := db.Where("uuid = ?", uuid).First(&exist).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("unauthorized: client is not pre-registered")
		}
		return err
	}
	if strings.TrimSpace(exist.Token) == "" {
		return errors.New("unauthorized: pre-registered client token is empty")
	}
	// token 以 sha256 哈希存储（audit-M1），比对时同时接受哈希形式和存量明文形式。
	if !clients.TokenMatches(exist.Token, secret) {
		return errors.New("unauthorized: token mismatch")
	}

	cpuName := ""
	if len(h.Cpu) > 0 {
		cpuName = h.Cpu[0]
	}
	gpuName := strings.Join(h.Gpu, "; ")
	osName := h.Platform
	if h.PlatformVersion != "" {
		osName = h.Platform + " " + h.PlatformVersion
	}
	clamp := func(v uint64) int64 {
		if v > uint64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(v)
	}
	updates := map[string]interface{}{
		"cpu_name":       cpuName,
		"arch":           h.Arch,
		"cpu_cores":      len(h.Cpu),
		"os":             osName,
		"kernel_version": h.PlatformVersion,
		"virtualization": h.Virtualization,
		"gpu_name":       gpuName,
		"mem_total":      clamp(h.MemTotal),
		"swap_total":     clamp(h.SwapTotal),
		"disk_total":     clamp(h.DiskTotal),
		"version":        h.Version,
		"updated_at":     time.Now(),
	}
	return db.Model(&models.Client{}).Where("uuid = ?", uuid).Updates(updates).Error
}

func checkedStateInt64(name string, value uint64) (int64, error) {
	if value > uint64(math.MaxInt64) {
		return 0, fmt.Errorf("%w: %s exceeds int64 range", common.ErrInvalidReport, name)
	}
	return int64(value), nil
}

func checkedStateInt(name string, value uint64) (int, error) {
	maxInt := uint64(^uint(0) >> 1)
	if value > maxInt {
		return 0, fmt.Errorf("%w: %s exceeds int range", common.ErrInvalidReport, name)
	}
	return int(value), nil
}

func validateNezhaStateArrays(st *proto.State) error {
	if len(st.Gpu) > 64 {
		return fmt.Errorf("%w: gpu array has too many entries", common.ErrInvalidReport)
	}
	for i, utilization := range st.Gpu {
		if math.IsNaN(utilization) || math.IsInf(utilization, 0) || utilization < 0 || utilization > 100 {
			return fmt.Errorf("%w: gpu[%d] is outside the supported range", common.ErrInvalidReport, i)
		}
	}
	if len(st.Temperatures) > 256 {
		return fmt.Errorf("%w: temperatures array has too many entries", common.ErrInvalidReport)
	}
	for i, sensor := range st.Temperatures {
		if sensor == nil {
			return fmt.Errorf("%w: temperatures[%d] is nil", common.ErrInvalidReport, i)
		}
		if len(sensor.Name) > 256 {
			return fmt.Errorf("%w: temperatures[%d].name is too long", common.ErrInvalidReport, i)
		}
		if math.IsNaN(sensor.Temperature) || math.IsInf(sensor.Temperature, 0) || sensor.Temperature < -273 || sensor.Temperature > 2000 {
			return fmt.Errorf("%w: temperatures[%d] is outside the supported range", common.ErrInvalidReport, i)
		}
	}
	return nil
}

// ingestState maps Nezha State into the same validated and quota-controlled
// cache path as native Agent reports. review-2026-08-16 P1-9
func ingestState(uuid string, st *proto.State) error {
	if st == nil {
		return fmt.Errorf("%w: missing Nezha state", common.ErrInvalidReport)
	}
	if err := validateNezhaStateArrays(st); err != nil {
		return err
	}
	// 用 clients 包的 TTL 缓存（review-P1 #13）：Nezha agent 通常 1s 一帧，
	// 原来每帧 db.Where("uuid = ?", uuid).First(&client) 是每秒 N 次纯冗余读
	// （mem/swap/disk total 变化频率是天级）。改成在 30s 缓存的全量列表里查 uuid，
	// 避免抢 SQLite 单写连接。
	allClients, cerr := clients.GetAllClientBasicInfoCached()
	if cerr != nil {
		return cerr
	}
	var client models.Client
	found := false
	for _, c := range allClients {
		if c.UUID == uuid {
			client = c
			found = true
			break
		}
	}
	if !found {
		return errors.New("unauthorized: client is not pre-registered")
	}
	memUsed, err := checkedStateInt64("mem_used", st.MemUsed)
	if err != nil {
		return err
	}
	swapUsed, err := checkedStateInt64("swap_used", st.SwapUsed)
	if err != nil {
		return err
	}
	diskUsed, err := checkedStateInt64("disk_used", st.DiskUsed)
	if err != nil {
		return err
	}
	netOutSpeed, err := checkedStateInt64("net_out_speed", st.NetOutSpeed)
	if err != nil {
		return err
	}
	netInSpeed, err := checkedStateInt64("net_in_speed", st.NetInSpeed)
	if err != nil {
		return err
	}
	netOutTransfer, err := checkedStateInt64("net_out_transfer", st.NetOutTransfer)
	if err != nil {
		return err
	}
	netInTransfer, err := checkedStateInt64("net_in_transfer", st.NetInTransfer)
	if err != nil {
		return err
	}
	uptime, err := checkedStateInt64("uptime", st.Uptime)
	if err != nil {
		return err
	}
	processCount, err := checkedStateInt("process_count", st.ProcessCount)
	if err != nil {
		return err
	}
	tcpCount, err := checkedStateInt("tcp_conn_count", st.TcpConnCount)
	if err != nil {
		return err
	}
	udpCount, err := checkedStateInt("udp_conn_count", st.UdpConnCount)
	if err != nil {
		return err
	}
	rep := common.Report{
		UUID: uuid,
		CPU:  common.CPUReport{Usage: st.Cpu},
		Ram:  common.RamReport{Total: client.MemTotal, Used: memUsed},
		Swap: common.RamReport{Total: client.SwapTotal, Used: swapUsed},
		Load: common.LoadReport{Load1: st.Load1, Load5: st.Load5, Load15: st.Load15},
		Disk: common.DiskReport{Total: client.DiskTotal, Used: diskUsed},
		Network: common.NetworkReport{
			Up:        netOutSpeed,
			Down:      netInSpeed,
			TotalUp:   netOutTransfer,
			TotalDown: netInTransfer,
		},
		Connections: common.ConnectionsReport{TCP: tcpCount, UDP: udpCount},
		Uptime:      uptime,
		Process:     processCount,
		UpdatedAt:   time.Now(),
	}
	if err := apiClient.SaveClientReportWithSize(uuid, rep, int64(gproto.Size(st))); err != nil {
		return err
	}
	// Only validated and admitted reports may update the realtime snapshot.
	ws.SetLatestReport(uuid, &rep)
	return nil
}

// ReportGeoIP: 保存 Agent 上报的 IP，并回填国家码/面板启动时间
func (s *nezhaCompatServer) ReportGeoIP(ctx context.Context, in *proto.GeoIP) (*proto.GeoIP, error) {
	uuid, _, _ := authFromContext(ctx)
	updates := map[string]interface{}{
		"updated_at": time.Now(),
	}
	var iso string
	if in != nil && in.Ip != nil {
		if v4 := strings.TrimSpace(in.Ip.Ipv4); v4 != "" {
			updates["ipv4"] = v4
			if GeoIpEnabled, _ := config.GetAs[bool](config.GeoIpEnabledKey, false); GeoIpEnabled {
				if ip := net.ParseIP(v4); ip != nil {
					if gi, _ := geoip.GetGeoInfo(ip); gi != nil {
						iso = gi.ISOCode
					}
				}
			}
		}
		if v6 := strings.TrimSpace(in.Ip.Ipv6); v6 != "" {
			updates["ipv6"] = v6
			if iso == "" { // 优先使用 v4 的国家码
				if GeoIpEnabled, _ := config.GetAs[bool](config.GeoIpEnabledKey, false); GeoIpEnabled {
					if ip := net.ParseIP(v6); ip != nil {
						if gi, _ := geoip.GetGeoInfo(ip); gi != nil {
							iso = gi.ISOCode
						}
					}
				}
			}
		}
	}
	if iso != "" {
		// UI 使用旗帜 emoji
		updates["region"] = geoip.GetRegionUnicodeEmoji(iso)
	}
	if len(updates) > 0 {
		if err := dbcore.GetDBInstance().Model(&models.Client{}).Where("uuid = ?", uuid).Updates(updates).Error; err != nil {
			log.Printf("[nezha] failed to write back GeoIP/region for client %s: %v", uuid, err)
		}
	}
	// 回写 GeoIP（包含国家码与面板启动时间）
	resp := &proto.GeoIP{Use6: in.GetUse6(), Ip: in.GetIp(), CountryCode: iso, DashboardBootTime: s.bootTime}
	return resp, nil
}
