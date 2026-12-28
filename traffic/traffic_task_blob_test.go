package traffic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// taskScopeGateStub 在既有 scopeGateStub 之上提供任务身份（对应生产
// trafficScopeGate.AllowedHosts 依赖 agent.RunInfoFrom(ctx).TaskID 的口径），
// 用来钉 traffic_blob 的 (task_id, blob_hash) 归属校验。
type taskScopeGateStub struct{ hosts map[int64][]string }

func (g taskScopeGateStub) AllowedHosts(ctx context.Context) ([]string, error) {
	id, _ := ctx.Value(scopeTaskKey{}).(int64)
	if id <= 0 {
		return nil, fmt.Errorf("缺少任务上下文：读取流量必须绑定到具体任务")
	}
	return g.hosts[id], nil
}

func (g taskScopeGateStub) TaskID(ctx context.Context) (int64, error) {
	id, _ := ctx.Value(scopeTaskKey{}).(int64)
	if id <= 0 {
		return 0, fmt.Errorf("缺少任务上下文：读取流量必须绑定到具体任务")
	}
	return id, nil
}

var _ ScopeGate = taskScopeGateStub{}
var _ TaskScopeGate = taskScopeGateStub{}

// TestTrafficBlobEnforcesTaskOwnership pins that traffic_blob must check
// (task_id, blob_hash) when the scope gate exposes caller task identity, even
// when both tasks are allowed the same host (host-scope alone is insufficient).
func TestTrafficBlobEnforcesTaskOwnership(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	// 两个任务共享同一个 host 范围：范围门不能区分这两份 blob。
	tr.SetScopeGate(taskScopeGateStub{hosts: map[int64][]string{
		1: {"shared.example.com"},
		2: {"shared.example.com"},
	}})

	seed := func(id string, taskID int64, body string) string {
		t.Helper()
		if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id,egress_decision)
VALUES(?,1,'shared.example.com','GET','/','http://shared.example.com/',200,'text/plain',?,?,'',?,'allow')`,
			id, len(body), len(body), taskID); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		hash := hex.EncodeToString(sum[:])
		p := filepath.Join(dir, "_blobs", "sha256", hash[:2], hash+".bin")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.DB().Exec(`INSERT INTO blob_refs(hash,exchange_id,task_id) VALUES(?,?,?)`, hash, id, taskID); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	hashA := seed("task-a-1", 1, "task A private spilled body")
	hashB := seed("task-b-1", 2, "task B private spilled body")

	out, isErr := callTrafficTool(t, tr, scopeCtx(1), "traffic_blob", map[string]any{"hash": hashB})
	if !isErr {
		t.Fatalf("同 host 不同任务的 blob 必须拒绝，实际返回：%s", out)
	}
	if strings.Contains(out, "task B private spilled body") {
		t.Fatalf("拒绝文案泄露了任务 B 正文：%s", out)
	}
	out, isErr = callTrafficTool(t, tr, scopeCtx(1), "traffic_blob", map[string]any{"hash": hashA})
	if isErr {
		t.Fatalf("本任务 blob 必须可读：%s", out)
	}
	// 范围门未暴露任务身份时，原有 host 范围门禁保留，不额外收窄。
	var _ actool.CoreTool = trafficTool(t, tr, "traffic_blob")
}
