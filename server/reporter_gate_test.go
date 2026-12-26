package server

import (
	"errors"
	"testing"
)

type reportGateFake struct {
	status      string
	evVer       int64
	repVer      int64
	hasReport   bool
	err         error
	calls       int
	lastFinding int64
}

func (f *reportGateFake) FindingReportGate(id int64) (string, int64, int64, bool, error) {
	f.calls++
	f.lastFinding = id
	return f.status, f.evVer, f.repVer, f.hasReport, f.err
}

// CARD-05：reporter 证据门真断言（含失败 fail-open 与裁决态不动）。
func TestShouldSkipReportFindingTrigger(t *testing.T) {
	const out = `{"finding_id":42,"status":"ok"}`
	cases := []struct {
		name   string
		agent  string
		tool   string
		output string
		gate   reportGateFake
		want   bool
	}{
		{"unverified skip", "reporter", "report_finding", out, reportGateFake{status: "unverified"}, true},
		{"same version report skip", "reporter", "report_finding", out, reportGateFake{status: "verified", evVer: 3, repVer: 3, hasReport: true}, true},
		{"verified no report allow", "reporter", "report_finding", out, reportGateFake{status: "verified", evVer: 3, repVer: -1}, false},
		{"evidence bumped allow", "reporter", "report_finding", out, reportGateFake{status: "verified", evVer: 4, repVer: 3, hasReport: true}, false},
		{"non-reporter allow", "worker", "report_finding", out, reportGateFake{status: "unverified"}, false},
		{"other tool allow", "reporter", "record_fact", out, reportGateFake{status: "unverified"}, false},
		{"unparsable fail-open", "reporter", "report_finding", `{"no_id":1}`, reportGateFake{status: "unverified"}, false},
		{"db error fail-open", "reporter", "report_finding", out, reportGateFake{err: errors.New("db down")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.gate
			if got := shouldSkipReportFindingTrigger(tc.agent, tc.tool, tc.output, &g); got != tc.want {
				t.Fatalf("skip=%v want=%v", got, tc.want)
			}
			if tc.want && g.lastFinding != 42 {
				t.Fatalf("应按 finding_id=42 查门控，实际 %d", g.lastFinding)
			}
		})
	}
}
