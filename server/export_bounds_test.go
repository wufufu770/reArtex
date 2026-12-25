package server

// 步骤 3 审计修复回归：证据 ZIP 有界读取、LLM 熔断状态镜像有界队列、
// 合并窗口正文条数上限。凭据脱敏/跨行 PEM/multipart 与查询串脱敏一并钉住，
// 避免有界读改造破坏 replay.http 与 manifest SHA-256。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestReadExportBodyLimitTruncates(t *testing.T) {
	note := string(exportBodyTruncatedNote(64))
	cases := []struct {
		name      string
		length    int64
		body      string
		wantText  string
		truncated bool
		wantRead  int // 最多从 reader 读取的字节数
	}{
		{name: "未超限", length: 64, body: strings.Repeat("A", 64), wantText: strings.Repeat("A", 64), wantRead: 65},
		{name: "元数据声明超限", length: 200, body: strings.Repeat("B", 300), wantText: strings.Repeat("B", 64) + note, truncated: true, wantRead: 64},
		{name: "元数据少报但流超长", length: 10, body: strings.Repeat("C", 300), wantText: strings.Repeat("C", 64) + note, truncated: true, wantRead: 65},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &countingReader{r: strings.NewReader(tc.body)}
			got, truncated, err := readExportBodyLimit(r, tc.length, 64)
			if err != nil {
				t.Fatal(err)
			}
			if truncated != tc.truncated {
				t.Fatalf("truncated=%v，期望 %v", truncated, tc.truncated)
			}
			if string(got) != tc.wantText {
				t.Fatalf("正文不符: len=%d，期望 %d", len(got), len(tc.wantText))
			}
			if r.n > tc.wantRead {
				t.Fatalf("读取 %d 字节，超过有界上限 %d", r.n, tc.wantRead)
			}
		})
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestFindingsExportBoundedZipAndRedaction(t *testing.T) {
	const capBytes = 256
	stage := t.TempDir()
	writeBlob := func(data []byte) (string, int64) {
		sum := sha256.Sum256(data)
		h := hex.EncodeToString(sum[:])
		dir := filepath.Join(stage, "blobs", h[:2])
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, h+".bin"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return h, int64(len(data))
	}
	// 首部含敏感请求头与查询串；正文含跨行 PEM 私钥与 multipart 敏感字段独占值行，
	// 尾部以重复字节撑爆导出上限，验证有界截断后脱敏逻辑仍完整。
	reqBody := []byte("-----BEGIN PRIVATE KEY-----\nMIIEsecretPemLine\n-----END PRIVATE KEY-----\n" +
		"Content-Disposition: form-data; name=\"api_key\"\n\napi_key_secret_value\n" +
		strings.Repeat("A", capBytes+128))
	respBody := []byte(strings.Repeat("Z", capBytes+128))
	reqHash, reqLen := writeBlob(reqBody)
	respHash, respLen := writeBlob(respBody)

	f := reproDocxFinding("")
	f.TrafficBindings = f.TrafficBindings[:1]
	f.TrafficBindings[0].Snapshot = db.TrafficEvidenceSnapshot{
		ID: "snap-bound", Method: "POST", URL: "http://target.local/api/order/42?access_token=QUERYSECRET&q=ok", Status: 200,
		ReqHead:  "POST /api/order/42?access_token=QUERYSECRET&q=ok HTTP/1.1\r\nHost: target.local\r\nCookie: session=SECRET-A\r\n",
		RespHead: "HTTP/1.1 200 OK\r\nContent-Type: text/plain",
		ReqHash:  reqHash, ReqLen: reqLen, RespHash: respHash, RespLen: respLen,
	}
	pack := func() []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		if err := writeFindingsZipEntriesWithCap(zw, []*db.DBFinding{f}, stage, time.Unix(0, 0).UTC(), capBytes); err != nil {
			t.Fatalf("有界 ZIP 导出失败: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	first := pack()
	second := pack()
	if !bytes.Equal(first, second) {
		t.Fatal("有界 ZIP 两次导出应逐字节一致")
	}
	zr, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, entry := range zr.File {
		if !entry.Modified.UTC().Equal(exportZipModified) {
			t.Fatalf("ZIP 成员时间戳非确定性: %s (%v)", entry.Name, entry.Modified)
		}
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(r)
		closeErr := r.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取 ZIP 成员 %s 失败: %v %v", entry.Name, readErr, closeErr)
		}
		got[entry.Name] = data
	}
	prefix := "evidence/7/11/"
	note := string(exportBodyTruncatedNote(capBytes))
	wantBinLen := int64(capBytes) + int64(len(note))
	for _, side := range []string{"request", "response"} {
		binName, httpName := prefix+side+".bin", prefix+side+".http"
		if len(got[binName]) == 0 || len(got[httpName]) == 0 {
			t.Fatalf("缺少 %s / %s", httpName, binName)
		}
		if int64(len(got[binName])) != wantBinLen {
			t.Fatalf("%s 长度 %d，期望有界截断长度 %d", binName, len(got[binName]), wantBinLen)
		}
		if !strings.HasSuffix(string(got[binName]), note) {
			t.Fatalf("%s 缺少截断标注", binName)
		}
		head := f.TrafficBindings[0].Snapshot.ReqHead
		if side == "response" {
			head = f.TrafficBindings[0].Snapshot.RespHead
		}
		wantHTTP := strings.TrimRight(head, "\r\n") + "\n\n" + string(got[binName])
		if string(got[httpName]) != wantHTTP {
			t.Fatalf("%s 与 head+bodyBytes 不一致", httpName)
		}
	}
	var manifest findingEvidenceManifest
	if err := json.Unmarshal(got[prefix+"manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.SHA256) != 5 {
		t.Fatalf("manifest 应含 5 个成员 SHA-256，实际 %+v", manifest.SHA256)
	}
	for name, want := range manifest.SHA256 {
		if gotHash := sha256Hex(got[prefix+name]); gotHash != want {
			t.Fatalf("SHA-256 不匹配: %s", name)
		}
	}
	replay := string(got[prefix+"replay.http"])
	for _, want := range []string{
		"仅授权环境人工重放", "Host: {{Host}}", "Cookie: {{Cookie}}",
		"access_token={{access_token}}", credentialRedactionPlaceholder, strings.TrimSpace(note),
	} {
		if !strings.Contains(replay, want) {
			t.Fatalf("有界导出 replay.http 缺少 %q:\n%s", want, replay[:min(len(replay), 1200)])
		}
	}
	for _, secret := range []string{"QUERYSECRET", "SECRET-A", "target.local", "MIIEsecretPemLine", "api_key_secret_value"} {
		if strings.Contains(replay, secret) {
			t.Fatalf("有界导出 replay.http 泄露 %q", secret)
		}
	}
}

func TestLLMHealthMirrorBoundedQueueAndClose(t *testing.T) {
	m := newLLMHealthMirror(nil)
	defer m.Close()
	for i := 0; i < llmHealthMirrorQueueSize+64; i++ {
		m.enqueue(llmHealthMirrorJob{kind: "save", profileID: int64(i)})
	}
	if len(m.jobs) != llmHealthMirrorQueueSize {
		t.Fatalf("队列长度 %d，期望上限 %d", len(m.jobs), llmHealthMirrorQueueSize)
	}
	first := <-m.jobs
	if first.profileID != 64 {
		t.Fatalf("满队列应淘汰最旧未决项，队首 profileID=%d，期望 64", first.profileID)
	}
	m.Close()
	<-m.ctx.Done()
	// 取消后入队应立即返回，不再堆积。
	for i := 0; i < 10; i++ {
		m.enqueue(llmHealthMirrorJob{kind: "clear"})
	}
	reg, mirror := newLLMHealthRegistryWithMirror(nil)
	if reg == nil || mirror != nil {
		t.Fatal("pg=nil 时应退化为纯内存注册器且不创建镜像 worker")
	}
}

func TestMirrorPendingBodyCap(t *testing.T) {
	m := newTaskSessionMirror()
	entry := &mirrorPending{}
	total := mirrorPendingBodyCap + 40
	for i := 0; i < total; i++ {
		m.appendPendingLocked("task:worker:result", entry, "body-"+strconv.Itoa(i))
	}
	if len(entry.bodies) != mirrorPendingBodyCap {
		t.Fatalf("合并窗口正文条数 %d，期望上限 %d", len(entry.bodies), mirrorPendingBodyCap)
	}
	if entry.dropped != 40 {
		t.Fatalf("淘汰计数 %d，期望 40", entry.dropped)
	}
	if want := "body-" + strconv.Itoa(total-mirrorPendingBodyCap); entry.bodies[0] != want {
		t.Fatalf("淘汰最旧项后队首为 %q，期望 %q", entry.bodies[0], want)
	}
	if want := "body-" + strconv.Itoa(total-1); entry.bodies[len(entry.bodies)-1] != want {
		t.Fatalf("最新正文未保留: %q，期望 %q", entry.bodies[len(entry.bodies)-1], want)
	}
}
