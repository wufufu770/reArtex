package server

// F2A-4：多候选端点切换不得把原始 base_url / 错误 URL 写进日志、切换历史、
// /api/llm 健康卡与 llm_records；切换/限次判定零放宽。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

type f2aFailProvider struct{ err error }

func (p f2aFailProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, p.err)
	}
}
func (p f2aFailProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, p.err
}

type f2aOKProvider struct{}

func (f2aOKProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {}
}
func (f2aOKProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

func TestEndpointFailoverRedactsURLsInLogsRecordsAndStatus(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	s := &Server{m: m}

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	secretA := "REDCRED_A_987"
	secretB := "REDCRED_B_654"
	urlA := "https://user:pwA@llm-a.example.com/v1?key=" + secretA
	urlB := "https://user:pwB@llm-b.example.com/v1?key=" + secretB

	// 候选构建失败日志不得回显原始 URL/构建错误原文。
	logBuf.Reset()
	_, alive := buildEndpointProviders([]string{urlA}, func(baseURL string) (llm.Provider, error) {
		return nil, fmt.Errorf("候选 %s 构建失败", baseURL)
	})
	if alive != 0 {
		t.Fatalf("构建失败候选不应计为可用: alive=%d", alive)
	}
	if got := logBuf.String(); strings.Contains(got, secretA) || strings.Contains(got, "pwA") {
		t.Fatalf("候选构建日志泄漏凭据: %s", got)
	}

	concreteErr := errors.New(`Post "https://user:pwA@llm-a.example.com/v1?key=` + secretA + `": dial tcp connection refused`)
	f := newEndpointFailover(4242, "f2a-profile", []string{urlA, urlB},
		[]llm.Provider{f2aFailProvider{err: concreteErr}, f2aOKProvider{}},
		func(from, to, cause string) { s.recordEndpointSwitch(4242, "f2a-profile", from, to, cause) })
	if f == nil {
		t.Fatal("双候选应装配 failover")
	}

	logBuf.Reset()
	// 驱动一次端点切换（连接类失败，判定与限次零放宽）。
	_, err = streamWithFailover(f, func(prov llm.Provider) (int, bool, error) {
		_, _, _, e := prov.Complete(context.Background(), llm.CompletionRequest{})
		return 0, false, e
	})
	if err != nil {
		t.Fatalf("切换至可用候选应成功: %v", err)
	}
	if f.cur != 1 || len(f.switches) != 1 {
		t.Fatalf("连接失败应切到下一候选并留一条切换历史: cur=%d switches=%d", f.cur, len(f.switches))
	}

	// 切换历史、健康卡、日志、llm_records 全链路不得含原始 URL/凭据。
	st := f.status()
	secrets := []string{secretA, secretB, "pwA", "pwB", "?key=", "user:pw"}
	for _, sw := range st.Switches {
		for _, field := range []string{sw.From, sw.To, sw.Cause} {
			for _, sec := range secrets {
				if strings.Contains(field, sec) {
					t.Fatalf("切换历史泄漏凭据 %q: %+v", sec, sw)
				}
			}
		}
	}
	for _, cand := range st.Candidates {
		raw := fmt.Sprint(cand["url"])
		for _, sec := range secrets {
			if strings.Contains(raw, sec) {
				t.Fatalf("健康卡候选 URL 泄漏凭据 %q: %s", sec, raw)
			}
		}
	}
	if got := logBuf.String(); strings.Contains(got, secretA) || strings.Contains(got, secretB) || strings.Contains(got, "?key=") {
		t.Fatalf("切换日志泄漏凭据: %s", got)
	}
	rows, dberr := m.pg.Query(`SELECT raw_response FROM llm_records WHERE worker='llm-failover' ORDER BY id DESC LIMIT 5`)
	if dberr != nil {
		t.Fatalf("查 llm_records: %v", dberr)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		found = true
		for _, sec := range secrets {
			if strings.Contains(raw, sec) {
				t.Fatalf("llm_records 切换留痕泄漏凭据 %q: %s", sec, raw)
			}
		}
	}
	if !found {
		t.Fatal("切换应落 llm_records 观测行")
	}

	// 限次与切换判定零放宽：额度/认证重派上限仍生效。
	f2 := newEndpointFailover(4243, "f2a-caps", []string{urlA, urlB},
		[]llm.Provider{f2aFailProvider{err: concreteErr}, f2aFailProvider{err: concreteErr}}, nil)
	quotaErr := errors.New("insufficient_quota")
	for i := 0; i < LaneQuotaRedeployMax; i++ {
		if !f2.redeployAllowed(quotaErr) {
			t.Fatalf("额度重派第 %d 次应允许", i+1)
		}
		f2.noteRedeploy(quotaErr)
	}
	if f2.redeployAllowed(quotaErr) {
		t.Fatal("额度重派超过上限必须拒绝")
	}
}
