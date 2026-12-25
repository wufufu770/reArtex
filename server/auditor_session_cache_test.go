package server

// AUDITOR-SESSION-CACHE-1：auditor 请求带稳定 session id，不改裁决语义。

import (
	"os"
	"strings"
	"testing"
)

func TestAuditorUsesStableSessionID(t *testing.T) {
	b, err := os.ReadFile("auditor_gate.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `transcript.WithSessionID(actx, "auditor")`) {
		t.Fatal("auditor 请求须带稳定 session id")
	}
}
