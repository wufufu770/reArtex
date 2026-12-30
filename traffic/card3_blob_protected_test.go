package traffic

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// 卡3：traffic.gcBlobs 删前必须询问宿主只读保护回调；回调判真或读错（fail-closed）
// 一律跳过该 hash，不删物理文件；回调判假且无错时保持既有孤儿回收语义。
func TestCard3GCBlobsHonorsBlobProtectedFailClosed(t *testing.T) {
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	content := []byte("pg-blobstore-only-spill-payload")

	setup := func(t *testing.T) (*Traffic, string) {
		t.Helper()
		tr, dir := openTraffic(t)
		p := filepath.Join(dir, "_blobs", "sha256", hash[:2], hash+".bin")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return tr, p
	}
	assertKept := func(p string) {
		t.Helper()
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("受保护 blob 不得被 GC 删除: %v", err)
		}
		if string(got) != string(content) {
			t.Fatalf("受保护 blob 内容变化: got=%q", string(got))
		}
	}

	// ① 回调返回 (true, nil)：PG 仍引用该 hash ⇒ 跳过不删。
	tr, p := setup(t)
	tr.SetBlobProtected(func(h string) (bool, error) {
		if h != hash {
			t.Errorf("回调收到非预期 hash: %s", h)
		}
		return true, nil
	})
	if err := tr.gcBlobs(); err != nil {
		t.Fatal(err)
	}
	assertKept(p)

	// ② 回调返回 (false, err)：读错 fail-closed ⇒ 跳过不删。
	tr, p = setup(t)
	tr.SetBlobProtected(func(h string) (bool, error) {
		return false, errors.New("模拟 PG blobstore_refs 读取失败")
	})
	if err := tr.gcBlobs(); err != nil {
		t.Fatal(err)
	}
	assertKept(p)

	// ③ 回调返回 (false, nil)：确认非受保护孤儿仍按既有语义回收。
	tr, p = setup(t)
	tr.SetBlobProtected(func(string) (bool, error) { return false, nil })
	if err := tr.gcBlobs(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("非受保护孤儿应被回收: err=%v", err)
	}
}
