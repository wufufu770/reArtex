package llmrec

// 1A 前缀净成本账本的旁写契约：
//  1. 每次 llm_usage 记账旁写一条 llm_prefix_usage，字段与已有 recorder 元数据对齐；
//  2. 旁写失败只记日志，不影响主记账、不影响请求结果、不放宽任何门控。

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

type prefixUsageProvider struct {
	completeProvider
	usage llm.Usage
	err   error
}

func (p prefixUsageProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}},
		"stop", p.usage, p.err
}

func (p prefixUsageProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart, Usage: p.usage}, nil) {
			return
		}
		if p.err != nil {
			yield(llm.StreamEvent{}, p.err)
		}
	}
}

func openPrefixLedgerDB(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("requires isolated derived test database (%v)", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func TestPrefixLedgerSideWrittenAlongsideUsage(t *testing.T) {
	pg := openPrefixLedgerDB(t)
	prof := "prefix-ledger-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, prof)
		_, _ = pg.Exec(`DELETE FROM llm_prefix_usage WHERE profile=$1`, prof)
	})

	usage := llm.Usage{InputTokens: 1000, OutputTokens: 80, CacheReadTokens: 600, CacheWriteTokens: 200}
	ctx := WithWorker(WithTaskID(transcript.WithSessionID(t.Context(), "exp42-worker-i7"), "4242"), "worker")
	rec := Wrap(prefixUsageProvider{usage: usage}, pg, "fixture-prefix-model", prof, "", "", func() bool { return false })
	_, stop, got, err := rec.Complete(ctx, llm.CompletionRequest{})
	if err != nil || stop != "stop" || got != usage {
		t.Fatalf("Complete 应原样透传: stop=%q usage=%+v err=%v", stop, got, err)
	}

	// 主记账与旁写均同步落库；轮询容忍机器抖动。
	deadline := time.Now().Add(5 * time.Second)
	for {
		var uIn, uOut, uRead, uWrite int
		err = pg.QueryRow(`SELECT input_tokens, output_tokens, cache_read, cache_write
FROM llm_usage WHERE profile_name=$1`, prof).Scan(&uIn, &uOut, &uRead, &uWrite)
		var pIn, pOut, pRead, pWrite int
		var pTask, pSession, pAgent, pModel, pProfile, pReason, pBp, pFp string
		var pClear, pCompact, pHandoff int
		perr := pg.QueryRow(`SELECT COALESCE(task_id,''), COALESCE(session_id,''), COALESCE(agent_key,''),
    COALESCE(model,''), COALESCE(profile,''), COALESCE(invalidation_reason,''),
    COALESCE(breakpoint_hash,''), COALESCE(prefix_fingerprint,''),
    input_tokens, output_tokens, cache_read, cache_write, micro_clear, compaction, handoff
FROM llm_prefix_usage WHERE profile=$1`, prof).Scan(&pTask, &pSession, &pAgent, &pModel, &pProfile,
			&pReason, &pBp, &pFp, &pIn, &pOut, &pRead, &pWrite, &pClear, &pCompact, &pHandoff)
		if err == nil && perr == nil {
			if uIn != pIn || uOut != pOut || uRead != pRead || uWrite != pWrite {
				t.Fatalf("旁写 token 与主记账不一致: usage=%d/%d/%d/%d prefix=%d/%d/%d/%d",
					uIn, uOut, uRead, uWrite, pIn, pOut, pRead, pWrite)
			}
			if pTask != "4242" || pSession != "exp42-worker-i7" || pAgent != "worker" ||
				pModel != "fixture-prefix-model" || pProfile != prof {
				t.Fatalf("旁写元数据不符: %+v", map[string]string{
					"task": pTask, "session": pSession, "agent": pAgent, "model": pModel, "profile": pProfile})
			}
			if pReason != db.PrefixInvalidationUnobserved || pBp != "" || pFp != "" ||
				pClear != 0 || pCompact != 0 || pHandoff != 0 {
				t.Fatalf("未采集字段应落稳定口径: reason=%q bp=%q fp=%q %d/%d/%d",
					pReason, pBp, pFp, pClear, pCompact, pHandoff)
			}
			return
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("读 llm_usage: %v", err)
		}
		if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
			t.Fatalf("读 llm_prefix_usage: %v", perr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("主记账或旁写未出现: usage=%v prefix=%v", err, perr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPrefixLedgerSideWriteFailureIsBestEffort 通过临时移走旁写表制造失败：
// 主记账仍必须落库，请求结果与用量照常返回，旁写错误绝不能冒泡。
func TestPrefixLedgerSideWriteFailureIsBestEffort(t *testing.T) {
	pg := openPrefixLedgerDB(t)
	if _, err := pg.Exec(`ALTER TABLE llm_prefix_usage RENAME TO llm_prefix_usage_failure_bak`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pg.Exec(`ALTER TABLE llm_prefix_usage_failure_bak RENAME TO llm_prefix_usage`)
	}()

	prof := "prefix-ledger-fail-" + uuid.NewString()
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, prof) })
	usage := llm.Usage{InputTokens: 321, OutputTokens: 12, CacheReadTokens: 100, CacheWriteTokens: 20}
	ctx := WithTaskID(transcript.WithSessionID(t.Context(), "exp43-worker-i1"), "4343")
	rec := Wrap(prefixUsageProvider{usage: usage}, pg, "fixture-prefix-fail", prof, "", "", func() bool { return false })
	_, _, got, err := rec.Complete(ctx, llm.CompletionRequest{})
	if err != nil || got != usage {
		t.Fatalf("旁写失败不得影响请求: usage=%+v err=%v", got, err)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage WHERE profile_name=$1`, prof).Scan(&n); err != nil || n != 1 {
		t.Fatalf("主记账必须照常落库: n=%d err=%v", n, err)
	}
}
