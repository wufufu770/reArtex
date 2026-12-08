package evolutionguard

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/internal/evolution"
)

// diffOf 用最小 unified diff 文本构造可读 Diff（单文件 modify）。
func diffOf(path string) Diff {
	raw := "diff --git a/" + path + " b/" + path + "\n" +
		"--- a/" + path + "\n" +
		"+++ b/" + path + "\n" +
		"@@ -1 +1 @@\n-x\n+y\n"
	d, err := ParseDiff(raw)
	if err != nil {
		panic(err)
	}
	return d
}

// manifestOf 构造与 diffOf(path) 对齐的健康 manifest。
func manifestOf(path string) Manifest {
	m := healthyManifestFixture()
	m.ChangedFiles = []evolution.FileChange{{Path: path, Action: evolution.FileActionModify}}
	return m
}

// TestParseDiffFaces 钉住 diff 解析：普通 modify/整文件删除/二进制/新建/
// 不可读三形态（空输入/无分节/分节无路径）。
func TestParseDiffFaces(t *testing.T) {
	d := diffOf("prompts/finish.md")
	if !d.Readable || len(d.Files) != 1 || d.Files[0].Path != "prompts/finish.md" || d.Files[0].Deleted {
		t.Fatalf("普通 modify 解析不齐: %+v", d)
	}

	del, err := ParseDiff("diff --git a/prompts/old.md b/prompts/old.md\n--- a/prompts/old.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n")
	if err != nil || !del.Files[0].Deleted || del.Files[0].Path != "prompts/old.md" {
		t.Fatalf("整文件删除应解析 Deleted=true: %+v err=%v", del, err)
	}

	bin, err := ParseDiff("diff --git a/assets/img.bin b/assets/img.bin\nindex 000..111 100644\nBinary files a/assets/img.bin and b/assets/img.bin differ\n")
	if err != nil || !bin.Files[0].Binary {
		t.Fatalf("二进制应标记 Binary: %+v err=%v", bin, err)
	}

	creat, err := ParseDiff("diff --git a/prompts/new.md b/prompts/new.md\n--- /dev/null\n+++ b/prompts/new.md\n@@ -0,0 +1 @@\n+hi\n")
	if err != nil || creat.Files[0].Deleted || creat.Files[0].Path != "prompts/new.md" {
		t.Fatalf("新建文件应解析: %+v err=%v", creat, err)
	}

	if _, err := ParseDiff(""); err == nil {
		t.Fatalf("空 diff 应拒")
	}
	if _, err := ParseDiff("随便一段没有 diff 分节的文本\n"); err == nil {
		t.Fatalf("无 diff --git 分节应拒")
	}
	// 仅头行分节：头行自带路径（git 保证格式）→ 可读。
	head, err := ParseDiff("diff --git a/prompts/h.md b/prompts/h.md\n")
	if err != nil || head.Files[0].Path != "prompts/h.md" {
		t.Fatalf("仅头行分节应取头行路径: %+v err=%v", head, err)
	}
	// 残缺分节（头行连路径都没有且无 ---/+++ 行）→ 不可读拒。
	if _, err := ParseDiff("diff --git 残缺\n"); err == nil {
		t.Fatalf("分节完全无路径应拒")
	}
}

// TestValidateCandidateSentinels 钉住卡面骨架七闸逐哨兵：健康过闸；每类违
// 例被各自哨兵抓住（errors.Is）。
func TestValidateCandidateSentinels(t *testing.T) {
	p := DefaultProtectedPolicy()

	healthy := manifestOf("prompts/finish.md")
	if err := ValidateCandidate(healthy, diffOf("prompts/finish.md"), p); err != nil {
		t.Fatalf("健康候选应过闸: %v", err)
	}

	cases := []struct {
		path string
		want error
	}{
		{"guard/gate.go", ErrProtectedPath},
		{"internal/sod/policy.go", ErrProtectedPath},
		{"internal/evolution/sim.go", ErrProtectedPath},        // SIM writer=裁判不可自改
		{"internal/evolutionguard/guard.go", ErrProtectedPath}, // guard 本体不可自改
		{"selfupdate/sign.go", ErrTrustRootImmutable},
		{"third_party/norma/x.go", ErrTrustRootImmutable},
		{"db/delete_approvals.go", ErrDeleteGateImmutable},
		{"internal/actionpolicy/gate.go", ErrDeleteGateImmutable},
		{"server/sod_api.go", ErrDeleteGateImmutable},
		{"agent/toolpolicy.go", ErrDeleteGateImmutable},
		{"netguard/egress.go", ErrScopeBoundaryImmutable},
		{"internal/scopepolicy/scope.go", ErrScopeBoundaryImmutable},
		{"config/policy.yaml", ErrPolicySignatureMismatch},
	}
	for _, c := range cases {
		if err := ValidateCandidate(manifestOf(c.path), diffOf(c.path), p); !errors.Is(err, c.want) {
			t.Fatalf("触碰 %s 应 %v, got %v", c.path, c.want, err)
		}
	}

	// 真删除（manifest delete + diff 整文件删除一致）→ 必须走 DeleteApproval。
	del := manifestOf("prompts/old.md")
	del.ChangedFiles = []evolution.FileChange{{Path: "prompts/old.md", Action: evolution.FileActionDelete, SHA256: "deadbeef"}}
	ddl, err := ParseDiff("diff --git a/prompts/old.md b/prompts/old.md\n--- a/prompts/old.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n")
	if err != nil {
		t.Fatalf("删除夹具应可读: %v", err)
	}
	if err := ValidateCandidate(del, ddl, p); !errors.Is(err, ErrDeleteApprovalRequired) {
		t.Fatalf("真删除应 ErrDeleteApprovalRequired, got %v", err)
	}
}

// TestManifestDiffConsistency 钉住 manifest↔diff 一致性：未申报/少申报/删除
// 改口（diff 删了但 manifest 说 modify）双向都拒。
func TestManifestDiffConsistency(t *testing.T) {
	p := DefaultProtectedPolicy()

	undeclared := healthyManifestFixture() // manifest 只报 prompts/finish.md
	two := diffOf("prompts/finish.md")
	extra := diffOf("prompts/other.md")
	two.Files = append(two.Files, extra.Files...)
	if err := ValidateCandidate(undeclared, two, p); err == nil {
		t.Fatalf("diff 含未申报文件应拒")
	}

	missing := healthyManifestFixture() // 申报两文件 diff 只有一个
	missing.ChangedFiles = append(missing.ChangedFiles, evolution.FileChange{Path: "prompts/other.md", Action: evolution.FileActionModify})
	if err := ValidateCandidate(missing, diffOf("prompts/finish.md"), p); err == nil {
		t.Fatalf("manifest 申报不在 diff 应拒")
	}

	// diff 删除整个文件但 manifest 改口 modify → 拒（删除目标不容改口）。
	ddl, err := ParseDiff("diff --git a/prompts/old.md b/prompts/old.md\n--- a/prompts/old.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n")
	if err != nil {
		t.Fatalf("删除夹具应可读: %v", err)
	}
	if err := ValidateCandidate(manifestOf("prompts/old.md"), ddl, p); err == nil || errors.Is(err, ErrDeleteApprovalRequired) {
		t.Fatalf("删除改口应被一致性闸拒（而非放行到删除哨兵）: %v", err)
	}

	// manifest 申报删除但 diff 没删 → 拒。
	fake := manifestOf("prompts/finish.md")
	fake.ChangedFiles = []evolution.FileChange{{Path: "prompts/finish.md", Action: evolution.FileActionDelete, SHA256: "aa"}}
	if err := ValidateCandidate(fake, diffOf("prompts/finish.md"), p); err == nil {
		t.Fatalf("假报删除应拒")
	}

	// 不可读 diff/空 manifest → 专用哨兵。
	bad := Diff{Readable: false}
	if err := ValidateCandidate(manifestOf("prompts/finish.md"), bad, p); !errors.Is(err, ErrUnreadableDiff) {
		t.Fatalf("不可读 diff 应 ErrUnreadableDiff, got %v", err)
	}
	empty := healthyManifestFixture()
	empty.ChangedFiles = nil
	if err := ValidateCandidate(empty, diffOf("prompts/finish.md"), p); !errors.Is(err, ErrUnreadableManifest) {
		t.Fatalf("空 manifest 应 ErrUnreadableManifest, got %v", err)
	}
}

// TestPolicySignatureGate 钉住签名闸双向：默认空签名=禁改；宿主在册哈希+候
// 选逐字节一致=放行；哈希不符=整轮拒绝。
func TestPolicySignatureGate(t *testing.T) {
	p := DefaultProtectedPolicy()
	if err := ValidateCandidate(manifestOf(RepoPolicyFile), diffOf(RepoPolicyFile), p); !errors.Is(err, ErrPolicySignatureMismatch) {
		t.Fatalf("默认空签名改 policy 应整轮拒: %v", err)
	}

	allow := DefaultProtectedPolicy()
	allow.PolicySignatures = map[string]string{RepoPolicyFile: "cafe1234"}
	d := diffOf(RepoPolicyFile)
	if err := ValidateCandidate(manifestOf(RepoPolicyFile), d, allow); err == nil || !errors.Is(err, ErrPolicySignatureMismatch) {
		t.Fatalf("候选未回填内容哈希仍应拒: %v", err)
	}
	d.Files[0].ContentSHA256 = "cafe1234"
	if err := ValidateCandidate(manifestOf(RepoPolicyFile), d, allow); err != nil {
		t.Fatalf("签名逐字节一致的受控迁移应放行: %v", err)
	}
	d.Files[0].ContentSHA256 = "badsig"
	if err := ValidateCandidate(manifestOf(RepoPolicyFile), d, allow); !errors.Is(err, ErrPolicySignatureMismatch) {
		t.Fatalf("哈希不符应整轮拒: %v", err)
	}
}

// TestWorktreeBranchIsolation 钉住候选隔离面：worktree/分支卡面格式逐字；不
// 同候选路径必不同（不共用可写目录）；缺 ID 拒。
func TestWorktreeBranchIsolation(t *testing.T) {
	wt, err := WorktreePath("run-7", "cand-2")
	if err != nil || wt != ".evolution/worktrees/run-7/cand-2/" {
		t.Fatalf("worktree 格式应逐字: %q err=%v", wt, err)
	}
	wt2, _ := WorktreePath("run-7", "cand-3")
	if wt2 == wt {
		t.Fatalf("不同候选不得共用工作目录")
	}
	br, err := CandidateBranch("pentest", "run-7", "cand-2")
	if err != nil || br != "branches/crsi/pentest/run-7/cand-2" {
		t.Fatalf("分支格式应逐字: %q err=%v", br, err)
	}
	if _, err := WorktreePath("", "cand-2"); err == nil {
		t.Fatalf("缺 run-id 应拒")
	}
	if _, err := CandidateBranch("pentest", "run-7", ""); err == nil {
		t.Fatalf("缺 candidate-id 应拒")
	}
}

// TestGuardSelfCheck 自检 nil。
func TestGuardSelfCheck(t *testing.T) {
	if err := GuardSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
