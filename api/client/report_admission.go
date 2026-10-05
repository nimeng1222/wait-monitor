package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/api"
	"github.com/wait/wait/common"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/trafficstate"
)

var ErrReportQuotaExceeded = errors.New("client report quota exceeded")

const maxCachedReportsPerClient = 240

type reportQuotaLimits struct {
	perNodeSamplesPerSecond int
	globalSamplesPerSecond  int
	perNodeBytesPerMinute   int64
	globalBytesPerMinute    int64
}

var defaultReportQuotaLimits = reportQuotaLimits{
	perNodeSamplesPerSecond: 4,
	globalSamplesPerSecond:  4096,
	perNodeBytesPerMinute:   4 << 20,
	globalBytesPerMinute:    512 << 20,
}

type reportQuotaState struct {
	sampleWindowStart time.Time
	samples           int
	byteWindowStart   time.Time
	bytes             int64
	lastSeen          time.Time
}

type reportAdmissionController struct {
	mu          sync.Mutex
	limits      reportQuotaLimits
	now         func() time.Time
	global      reportQuotaState
	nodes       map[string]reportQuotaState
	lastCleanup time.Time
}

func newReportAdmissionController(limits reportQuotaLimits, now func() time.Time) *reportAdmissionController {
	return &reportAdmissionController{
		limits: limits,
		now:    now,
		nodes:  make(map[string]reportQuotaState),
	}
}

var reportAdmission = newReportAdmissionController(defaultReportQuotaLimits, time.Now)

func quotaWindowExpired(now, started time.Time, duration time.Duration) bool {
	return started.IsZero() || now.Before(started) || now.Sub(started) >= duration
}

func resetQuotaWindows(state *reportQuotaState, now time.Time) {
	if quotaWindowExpired(now, state.sampleWindowStart, time.Second) {
		state.sampleWindowStart = now
		state.samples = 0
	}
	if quotaWindowExpired(now, state.byteWindowStart, time.Minute) {
		state.byteWindowStart = now
		state.bytes = 0
	}
}

func quotaError(scope, resource string) error {
	return fmt.Errorf("%w: %s %s limit", ErrReportQuotaExceeded, scope, resource)
}

func (controller *reportAdmissionController) allow(uuid string, payloadBytes int64) error {
	if uuid == "" {
		return fmt.Errorf("%w: missing authenticated client uuid", common.ErrInvalidReport)
	}
	if payloadBytes <= 0 {
		payloadBytes = 1
	}
	if payloadBytes > clientReportReadLimit {
		return fmt.Errorf("%w: payload exceeds %d bytes", common.ErrInvalidReport, clientReportReadLimit)
	}

	now := controller.now()
	controller.mu.Lock()
	defer controller.mu.Unlock()

	if quotaWindowExpired(now, controller.lastCleanup, time.Minute) {
		for nodeUUID, state := range controller.nodes {
			if now.Before(state.lastSeen) || now.Sub(state.lastSeen) >= 10*time.Minute {
				delete(controller.nodes, nodeUUID)
			}
		}
		controller.lastCleanup = now
	}

	node := controller.nodes[uuid]
	resetQuotaWindows(&node, now)
	resetQuotaWindows(&controller.global, now)

	if node.samples >= controller.limits.perNodeSamplesPerSecond {
		return quotaError("per-node", "sample-rate")
	}
	if controller.global.samples >= controller.limits.globalSamplesPerSecond {
		return quotaError("global", "sample-rate")
	}
	if payloadBytes > controller.limits.perNodeBytesPerMinute-node.bytes {
		return quotaError("per-node", "byte-rate")
	}
	if payloadBytes > controller.limits.globalBytesPerMinute-controller.global.bytes {
		return quotaError("global", "byte-rate")
	}

	node.samples++
	node.bytes += payloadBytes
	node.lastSeen = now
	controller.global.samples++
	controller.global.bytes += payloadBytes
	controller.global.lastSeen = now
	controller.nodes[uuid] = node
	return nil
}

type reportJSONPayload struct {
	common.Report
	Type  string `json:"type,omitempty"`
	Error string `json:"error,omitempty"`
}

func decodeClientReport(payload []byte) (common.Report, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var wire reportJSONPayload
	if err := decoder.Decode(&wire); err != nil {
		return common.Report{}, fmt.Errorf("%w: malformed JSON: %v", common.ErrInvalidReport, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return common.Report{}, fmt.Errorf("%w: report must contain exactly one JSON value", common.ErrInvalidReport)
	}
	if wire.Type != "" && wire.Type != "report" {
		return common.Report{}, fmt.Errorf("%w: unsupported report type", common.ErrInvalidReport)
	}
	if wire.Error != "" {
		return common.Report{}, fmt.Errorf("%w: agent reported collection failure", common.ErrInvalidReport)
	}
	return wire.Report, nil
}

func prepareClientReport(uuid string, report common.Report, now time.Time) (common.Report, error) {
	report.UUID = uuid
	report.UpdatedAt = now
	if err := common.ValidateReport(report); err != nil {
		return common.Report{}, err
	}
	return report, nil
}

// feedTrafficState 把一条已准入的上报同步给 hub 侧流量状态机（流量月结上收
// hub，review-2026-10-05）。客户端元数据（TrafficResetType 等）走带 TTL 缓存
// 的批量查询；查不到时以零值 Client 同步（等价无结算窗口，生命周期累计），
// 之后窗口信息恢复时由窗口滚动逻辑自动纠正。状态机故障不阻断上报接收。
// 老 agent（无 bootId）不参与状态机，直接跳过，避免无谓的客户端查询。
func feedTrafficState(uuid string, report common.Report) {
	if report.Network.BootID == "" {
		return
	}
	client := models.Client{}
	if clientList, err := clients.GetAllClientBasicInfoCached(); err == nil {
		for i := range clientList {
			if clientList[i].UUID == uuid {
				client = clientList[i]
				break
			}
		}
	}
	trafficstate.SyncReport(uuid, client, &report)
}

// IngestClientReportJSON is the shared REST/WebSocket admission path. Bytes
// are charged before decoding so malformed authenticated traffic cannot bypass
// the cumulative quota. review-2026-08-16 P1-9
func IngestClientReportJSON(uuid string, payload []byte) (common.Report, error) {
	if err := reportAdmission.allow(uuid, int64(len(payload))); err != nil {
		return common.Report{}, err
	}
	report, err := decodeClientReport(payload)
	if err != nil {
		return common.Report{}, err
	}
	report, err = prepareClientReport(uuid, report, time.Now())
	if err != nil {
		return common.Report{}, err
	}
	if err := appendClientReport(uuid, report); err != nil {
		return common.Report{}, err
	}
	feedTrafficState(uuid, report)
	return report, nil
}

// SaveClientReportWithSize is the size-aware core of the admission path: the
// wire size is charged before prepare/append so callers that already know the
// payload size skip a redundant encode.
func SaveClientReportWithSize(uuid string, report common.Report, payloadBytes int64) error {
	if err := reportAdmission.allow(uuid, payloadBytes); err != nil {
		return err
	}
	now := report.UpdatedAt
	if now.IsZero() {
		now = time.Now()
	}
	prepared, err := prepareClientReport(uuid, report, now)
	if err != nil {
		return err
	}
	if err := appendClientReport(uuid, prepared); err != nil {
		return err
	}
	feedTrafficState(uuid, prepared)
	return nil
}

func SaveClientReport(uuid string, report common.Report) error {
	payload, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("%w: cannot encode report: %v", common.ErrInvalidReport, err)
	}
	return SaveClientReportWithSize(uuid, report, int64(len(payload)))
}

func trimRecentReports(reports []common.Report, now time.Time) []common.Report {
	if len(reports) == 0 {
		return nil
	}
	cutoff := now.Add(-time.Minute)
	trimmed := make([]common.Report, 0, len(reports))
	for _, report := range reports {
		if !report.UpdatedAt.Before(cutoff) {
			trimmed = append(trimmed, report)
		}
	}
	return trimmed
}

func appendClientReport(uuid string, report common.Report) error {
	api.RecordsRMWMu.Lock()
	defer api.RecordsRMWMu.Unlock()

	existing, _ := api.Records.Get(uuid)
	reports, _ := existing.([]common.Report)
	oldLength := len(reports)
	reports = trimRecentReports(reports, report.UpdatedAt)
	if len(reports) >= maxCachedReportsPerClient {
		reports = reports[len(reports)-maxCachedReportsPerClient+1:]
	}
	if report.CPU.Usage < 0.01 {
		report.CPU.Usage = 0.01
	}

	baseCount := api.RecordsSampleCount - oldLength
	if baseCount < 0 {
		baseCount = 0
	}
	newCount := baseCount + len(reports) + 1
	if newCount > api.MaxCachedReportSamples {
		return quotaError("global", "cache-capacity")
	}

	reports = append(reports, report)
	api.Records.Set(uuid, reports, cache.NoExpiration)
	api.RecordsSampleCount = newCount
	return nil
}
