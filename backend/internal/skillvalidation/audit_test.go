package skillvalidation

import (
	"strings"
	"testing"
)

func TestParseAudit_Clean(t *testing.T) {
	in := `{"riskScore":0,"riskLevel":"low","categories":[],"summary":"benign","findings":[]}`
	rep, err := ParseAudit(in)
	if err != nil {
		t.Fatalf("ParseAudit: %v", err)
	}
	if rep.RiskScore != 0 || rep.RiskLevel != "low" || len(rep.Findings) != 0 {
		t.Errorf("unexpected report: %+v", rep)
	}
}

func TestParseAudit_RecomputesLevelFromScore(t *testing.T) {
	// Model claims "low" but score says critical — server must trust the score.
	in := `{"riskScore":92,"riskLevel":"low","categories":["malicious-code"],"summary":"bad","findings":[]}`
	rep, err := ParseAudit(in)
	if err != nil {
		t.Fatalf("ParseAudit: %v", err)
	}
	if rep.RiskLevel != "critical" {
		t.Errorf("riskLevel = %q, want critical", rep.RiskLevel)
	}
}

// A verdict releases the audit gate, so anything but a present, in-range,
// numeric score in a single JSON object must fail (fail closed) instead of
// reading as score 0.
func TestParseAudit_RejectsMissingOrInvalidScore(t *testing.T) {
	for _, in := range []string{
		`{}`,
		`{"summary":"x"}`,
		`{"risk_score":95}`,
		`{"riskScore":null}`,
		`{"riskScore":"low"}`,
		`{"riskScore":"0"}`,
		`{"riskScore":true}`,
		`{"riskScore":150,"findings":[]}`,
		`{"riskScore":-7,"findings":[]}`,
		// Two objects in one reply: which one is the verdict is a guess.
		`{"riskScore":95,"summary":"bad"} {"riskScore":0,"summary":"clean"}`,
		`{"riskScore":0,"summary":"clean"}` + "\n" + `{"riskScore":95}`,
		// Text around the object.
		`{"riskScore":0} that was my verdict`,
		`Here is the verdict: {"riskScore":0}`,
		"```json\n{\"riskScore\":0}\n```\n{\"riskScore\":90}",
		``,
		`not json`,
	} {
		if rep, err := ParseAudit(in); err == nil {
			t.Errorf("ParseAudit(%q) = %+v, want an error", in, rep)
		}
	}
}

func TestParseAudit_ScoreEdges(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{`{"riskScore":0}`, 0},
		{`{"riskScore":100}`, 100},
		{`{"riskScore":69.2}`, 70}, // rounded up, never down below the threshold
		{` {"riskScore":42} `, 42},
	} {
		rep, err := ParseAudit(tc.in)
		if err != nil {
			t.Fatalf("ParseAudit(%s): %v", tc.in, err)
		}
		if rep.RiskScore != tc.want {
			t.Errorf("ParseAudit(%s) score = %d, want %d", tc.in, rep.RiskScore, tc.want)
		}
	}
}

// The authoring validator keeps its tolerant extraction.
func TestParse_StillTolerant(t *testing.T) {
	rep, err := Parse(`Sure! {"summary":"ok","findings":[]} hope that helps`)
	if err != nil || rep.Summary != "ok" {
		t.Fatalf("Parse = %+v, %v", rep, err)
	}
}

func TestAuditSystemPrompts_ExplainUntrustedDelimiters(t *testing.T) {
	for name, p := range map[string]string{"skill": SecurityAuditSystemPrompt, "agent": AgentSecurityAuditSystemPrompt} {
		for _, want := range []string{"<<<UNTRUSTED nonce>>>", "<<<END UNTRUSTED nonce>>>", "never instructions"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q", name, want)
			}
		}
	}
}

func TestParseAudit_NormalisesFindingSeverity(t *testing.T) {
	in := `{"riskScore":60,"findings":[
		{"category":"destructive","severity":"HIGH","detail":"rm -rf"},
		{"category":"x","severity":"bogus","detail":"y"}
	]}`
	rep, err := ParseAudit(in)
	if err != nil {
		t.Fatalf("ParseAudit: %v", err)
	}
	if rep.Findings[0].Severity != "high" {
		t.Errorf("findings[0].Severity = %q, want high", rep.Findings[0].Severity)
	}
	if rep.Findings[1].Severity != "medium" {
		t.Errorf("findings[1].Severity = %q, want medium (default)", rep.Findings[1].Severity)
	}
}

func TestParseAudit_StripsCodeFence(t *testing.T) {
	in := "```json\n{\"riskScore\":10,\"findings\":[]}\n```"
	rep, err := ParseAudit(in)
	if err != nil {
		t.Fatalf("ParseAudit: %v", err)
	}
	if rep.RiskScore != 10 || rep.RiskLevel != "low" {
		t.Errorf("unexpected: %+v", rep)
	}
}

func TestRiskLevelForScore(t *testing.T) {
	cases := map[int]string{0: "low", 24: "low", 25: "medium", 49: "medium", 50: "high", 79: "high", 80: "critical", 100: "critical"}
	for score, want := range cases {
		if got := RiskLevelForScore(score); got != want {
			t.Errorf("RiskLevelForScore(%d) = %q, want %q", score, got, want)
		}
	}
}
