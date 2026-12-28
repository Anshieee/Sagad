package verify

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestReportFormatJUnit(t *testing.T) {
	r := &Report{
		ToolName: "stripe.customer_balance.credit",
		Mode:     ModeManifest,
		Phases: []PhaseResult{
			{Phase: PhaseHappyPathRoundtrip, Status: StatusPass, DurationMs: 120},
			{Phase: PhaseConcurrentDriftCAS, Status: StatusFail, DurationMs: 80, Detail: "balance drifted"},
			{Phase: PhaseGuardOrGateBoundary, Status: StatusSkip, DurationMs: 0, Detail: "no guard"},
		},
	}
	r.finalize()
	raw, err := r.FormatJUnit()
	if err != nil {
		t.Fatalf("FormatJUnit: %v", err)
	}
	s := string(raw)
	for _, want := range []string{
		`tests="3"`,
		`failures="1"`,
		`skipped="1"`,
		`<testcase name="HAPPY_PATH_ROUNDTRIP"`,
		`<failure message="balance drifted"`,
		`<skipped message="no guard"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in JUnit XML:\n%s", want, s)
		}
	}
	var parsed junitTestSuites
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JUnit XML: %v", err)
	}
}
