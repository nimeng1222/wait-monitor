package common

import (
	"strings"
	"testing"
)

// network.bootId 是可选字段：老 agent 不带（走 records 基线兼容路径），
// 新 agent 带 "boot-<unix秒>"。校验必须放行合法形态、拦截超长与非法字符，
// 防止任意字节经上报进入 traffic_states 存储。review-2026-10-05
func TestValidateReportNetworkBootID(t *testing.T) {
	base := Report{}

	cases := []struct {
		name    string
		bootID  string
		wantErr bool
	}{
		{"absent (legacy agent)", "", false},
		{"boot-time derived", "boot-1700000000", false},
		{"proc boot_id uuid", "5d3c8e2a-1b7f-4c9e-a0d2-6f8e1b3c5a7f", false},
		{"too long", strings.Repeat("a", 65), true},
		{"max length accepted", strings.Repeat("a", 64), false},
		{"space rejected", "boot 123", true},
		{"injection rejected", "x'; DROP TABLE traffic_states;--", true},
		{"unicode rejected", "boot-〇", true},
	}
	for _, tc := range cases {
		r := base
		r.Network.BootID = tc.bootID
		err := ValidateReport(r)
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
	}
}
