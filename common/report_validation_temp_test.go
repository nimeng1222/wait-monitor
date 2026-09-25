package common

import "testing"

func TestValidateReportHostTemp(t *testing.T) {
	base := Report{}

	ok := 42.0
	zero := 0.0
	bad := 999.0

	cases := []struct {
		name    string
		mut     func(*Report)
		wantErr bool
	}{
		{"nil", func(r *Report) {}, false},
		{"ok", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusOK, Value: &ok} }, false},
		{"ok zero", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusOK, Value: &zero} }, false},
		{"ok missing value", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusOK} }, true},
		{"ok out of range", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusOK, Value: &bad} }, true},
		{"unsupported", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusUnsupported} }, false},
		{"unsupported with value", func(r *Report) {
			r.HostTemp = &HostTempReport{Status: HostTempStatusUnsupported, Value: &zero}
		}, true},
		{"unavailable", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusUnavailable} }, false},
		{"error", func(r *Report) { r.HostTemp = &HostTempReport{Status: HostTempStatusError} }, false},
		{"bad status", func(r *Report) { r.HostTemp = &HostTempReport{Status: "nope"} }, true},
	}
	for _, tc := range cases {
		r := base
		tc.mut(&r)
		err := ValidateReport(r)
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
	}
}

func TestValidHostTempCelsius(t *testing.T) {
	var nilReport *HostTempReport
	if _, ok := nilReport.ValidHostTempCelsius(); ok {
		t.Fatal("nil must be invalid")
	}
	zero := 0.0
	h := &HostTempReport{Status: HostTempStatusOK, Value: &zero}
	v, ok := h.ValidHostTempCelsius()
	if !ok || v != 0 {
		t.Fatalf("valid 0C must be ok: %v %v", v, ok)
	}
}

func TestHostTempStatusOrMissing(t *testing.T) {
	if HostTempStatusOrMissing(nil) != HostTempStatusMissing {
		t.Fatal("nil")
	}
	if HostTempStatusOrMissing(&HostTempReport{Status: HostTempStatusOK}) != HostTempStatusOK {
		t.Fatal("ok")
	}
	if HostTempStatusOrMissing(&HostTempReport{Status: "garbage"}) != HostTempStatusError {
		t.Fatal("garbage -> error")
	}
}
