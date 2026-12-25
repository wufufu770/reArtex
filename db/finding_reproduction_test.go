package db

// REPRO-SCHEMA-1：reproduction 有界校验与存量库兼容。

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateReproductionBoundsAndUnknownFields(t *testing.T) {
	if got, err := ValidateReproduction(nil); err != nil || got != nil {
		t.Fatalf("缺省应返回 nil: %q %v", got, err)
	}
	if got, err := ValidateReproduction(json.RawMessage(`{}`)); err != nil || len(got) == 0 {
		t.Fatalf("空对象应合法: %q %v", got, err)
	}
	valid := `{"entry_point":"https://target/login","prerequisites":["普通用户账号"],"steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n","response":"HTTP/1.1 200 OK\r\n\r\n{}","expected":"返回他人订单","proves":"越权读取"}],"provenance":"worker"}`
	if _, err := ValidateReproduction(json.RawMessage(valid)); err != nil {
		t.Fatalf("合法配方应通过: %v", err)
	}
	cases := []struct {
		name string
		raw  string
	}{
		{"非法 JSON", `{bad`},
		{"未知字段", `{"steps":[],"bogus":1}`},
		{"错误类型", `{"steps":"not-array"}`},
		{"超长 request", `{"steps":[{"request":"` + strings.Repeat("a", MaxReproRequestBytes+1) + `"}]}`},
	}
	for _, tc := range cases {
		if _, err := ValidateReproduction(json.RawMessage(tc.raw)); !errors.Is(err, ErrReproductionInvalid) {
			t.Fatalf("%s 应返回 ErrReproductionInvalid: %v", tc.name, err)
		}
	}
	tooMany := Reproduction{Steps: make([]ReproStep, MaxReproSteps+1)}
	raw, _ := json.Marshal(tooMany)
	if _, err := ValidateReproduction(raw); !errors.Is(err, ErrReproductionInvalid) {
		t.Fatalf("超过步骤上限应拒绝: %v", err)
	}
}

func TestEnsureFindingReproductionSchemaIdempotent(t *testing.T) {
	d, _, _ := testSetup(t)
	if err := d.EnsureFindingReproductionSchema(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := d.EnsureFindingReproductionSchema(); err != nil {
			t.Fatal(err)
		}
	}
	_, err := d.Exec(`INSERT INTO findings (vulnclass, severity, summary, evidence) VALUES ('越权','high','s','e')`)
	if err != nil {
		t.Fatal(err)
	}
	var repro []byte
	if err := d.QueryRow(`SELECT reproduction FROM findings LIMIT 1`).Scan(&repro); err != nil {
		t.Fatal(err)
	}
	if len(repro) != 0 {
		t.Fatalf("存量行 reproduction 应为空: %q", repro)
	}
	if err := d.SetFindingReproduction(1, json.RawMessage(`{"steps":[]}`)); err != nil {
		t.Fatal(err)
	}
	f, err := d.GetFinding(1)
	if err != nil || f == nil {
		t.Fatalf("详情读回失败: %+v %v", f, err)
	}
	var got Reproduction
	if err := json.Unmarshal(f.Reproduction, &got); err != nil || len(got.Steps) != 0 {
		t.Fatalf("详情应读回 reproduction: %q %v", f.Reproduction, err)
	}
}
