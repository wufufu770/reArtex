package main

import (
	"errors"
	"strings"
	"testing"
)

// OPS-REDACT-1：CLI 错误路径不得回显 DSN 凭据（URI 两形态 + keyword/value）。
func TestRedactErrDoesNotLeakCredentials(t *testing.T) {
	cases := []struct {
		in      string
		secrets []string
	}{
		{`dial postgres://alice:s3cr3t@172.20.0.2:5432/artex_test_x: connection refused`, []string{"s3cr3t"}},
		{`dial postgresql://bob:p4ssw0rd@db.internal/artex: timeout`, []string{"p4ssw0rd"}},
		{`connect: host=db user=alice password=k3yw0rd dbname=artex`, []string{"k3yw0rd"}},
		{`two postgres://u:a@h1/db and postgresql://v:b@h2/db`, []string{":a@", ":b@"}},
	}
	for _, tc := range cases {
		got := redactErr(errors.New(tc.in))
		for _, secret := range tc.secrets {
			if strings.Contains(got, secret) {
				t.Fatalf("凭据 %q 泄露: %s", secret, got)
			}
		}
		if !strings.Contains(got, "***") {
			t.Fatalf("应保留脱敏标记: %s", got)
		}
	}
	if got := redactErr(nil); got != "" {
		t.Fatalf("nil 错误应为空串，实际 %q", got)
	}
}
