package db

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// restrictedRoleDSN 基于管理 DSN 派生出「受限运行角色」同库 DSN（只换 userinfo）。
func restrictedRoleDSN(t *testing.T, adminDSN, role, pass string) string {
	t.Helper()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	u.User = url.UserPassword(role, pass)
	return u.String()
}

// TestW1DRuntimeRoleAuditTablesAppendOnly 钉住 P1-3 修复（替换后审查报告 §2）：
// 运行期受限角色对审计链两表（audit_events / audit_anchors）只有 SELECT/INSERT，
// 没有 UPDATE/DELETE；其它业务表 DML 不受影响；默认权限收窄到 SELECT/INSERT。
//
// 派生测试库上调用真实 role bootstrap（ensureRuntimeRole + applyRuntimeRoleGrants），
// 再以受限角色身份直连核验 has_table_privilege 与实际 DML 拒绝。
func TestW1DRuntimeRoleAuditTablesAppendOnly(t *testing.T) {
	adminDSN := testDSN(t)
	// Open 以 admin 身份把 schema 完整应用（含 audit_events / audit_anchors）。
	d, err := Open(adminDSN)
	if err != nil {
		t.Skipf("postgres unavailable (%v) - skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatalf("sql.Open(admin): %v", err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	conn, err := adminDB.Conn(t.Context())
	if err != nil {
		t.Fatalf("admin conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	const (
		role = "w1d_app_role"
		pass = "w1d_app_pass_2026"
	)
	roleDSN := restrictedRoleDSN(t, adminDSN, role, pass)
	// 冷启动角色自举（建角色 + 对齐口令），再跑与 scripts/db-role-bootstrap.sh 同一份
	// db/role_grants.sql（GUC artex.app_role 必须与 SQL 在同一条连接上）。
	if err := ensureRuntimeRole(t.Context(), conn, role, roleDSN); err != nil {
		t.Fatalf("ensureRuntimeRole: %v", err)
	}
	if err := applyRuntimeRoleGrants(t.Context(), conn, role); err != nil {
		t.Fatalf("applyRuntimeRoleGrants: %v", err)
	}

	appDB, err := sql.Open("pgx", roleDSN)
	if err != nil {
		t.Fatalf("sql.Open(role): %v", err)
	}
	t.Cleanup(func() { _ = appDB.Close() })
	if err := appDB.PingContext(t.Context()); err != nil {
		t.Fatalf("restricted role ping: %v", err)
	}

	checkPriv := func(table string, wantSelect, wantInsert, wantUpdate, wantDelete bool) {
		t.Helper()
		var sel, ins, upd, del bool
		err := appDB.QueryRowContext(t.Context(), `SELECT
			has_table_privilege(current_user, $1, 'SELECT'),
			has_table_privilege(current_user, $1, 'INSERT'),
			has_table_privilege(current_user, $1, 'UPDATE'),
			has_table_privilege(current_user, $1, 'DELETE')`, table).Scan(&sel, &ins, &upd, &del)
		if err != nil {
			t.Fatalf("has_table_privilege(%s): %v", table, err)
		}
		if sel != wantSelect || ins != wantInsert || upd != wantUpdate || del != wantDelete {
			t.Fatalf("privileges on %s = (SELECT=%v INSERT=%v UPDATE=%v DELETE=%v), want (%v %v %v %v)",
				table, sel, ins, upd, del, wantSelect, wantInsert, wantUpdate, wantDelete)
		}
	}

	// 审计两表：SELECT/INSERT 保留，UPDATE/DELETE 必须撤销。
	for _, table := range []string{"public.audit_events", "public.audit_anchors"} {
		checkPriv(table, true, true, false, false)
	}
	// 实际执行 UPDATE/DELETE 必须被 PG 以 42501 拒掉（不是仅目录视图好看）。
	for _, stmt := range []string{
		`UPDATE public.audit_events SET reason='w1d-tamper' WHERE 1=0`,
		`DELETE FROM public.audit_events WHERE 1=0`,
		`UPDATE public.audit_anchors SET note='w1d-tamper' WHERE 1=0`,
		`DELETE FROM public.audit_anchors WHERE 1=0`,
	} {
		if _, err := appDB.ExecContext(t.Context(), stmt); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("受限角色执行 %q 应被权限拒绝，得到 err=%v", stmt, err)
		}
	}

	// 其它业务表 DML 不受影响。
	for _, table := range []string{"public.settings", "public.tasks", "public.findings", "public.agents", "public.companies"} {
		checkPriv(table, true, true, true, true)
	}
	key := fmt.Sprintf("w1d-probe-%d", time.Now().UnixNano())
	if _, err := appDB.ExecContext(t.Context(), `INSERT INTO settings(key, value) VALUES ($1, 'v1')`, key); err != nil {
		t.Fatalf("受限角色 INSERT 业务表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = adminDB.ExecContext(t.Context(), `DELETE FROM settings WHERE key=$1`, key) })
	if _, err := appDB.ExecContext(t.Context(), `UPDATE settings SET value='v2' WHERE key=$1`, key); err != nil {
		t.Fatalf("受限角色 UPDATE 业务表失败: %v", err)
	}
	if _, err := appDB.ExecContext(t.Context(), `DELETE FROM settings WHERE key=$1`, key); err != nil {
		t.Fatalf("受限角色 DELETE 业务表失败: %v", err)
	}

	// ALTER DEFAULT PRIVILEGES 收窄为 SELECT, INSERT（不含 UPDATE/DELETE）。
	rows, err := adminDB.QueryContext(t.Context(), `SELECT DISTINCT p.privilege_type
		FROM pg_default_acl d, aclexplode(d.defaclacl) p
		WHERE d.defaclrole = current_user::regrole
		  AND d.defaclnamespace = 'public'::regnamespace
		  AND d.defaclobjtype = 'r'
		  AND p.grantee = $1::regrole
		ORDER BY 1`, role)
	if err != nil {
		t.Fatalf("query pg_default_acl: %v", err)
	}
	var privs []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			t.Fatalf("scan pg_default_acl: %v", err)
		}
		privs = append(privs, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("pg_default_acl rows: %v", err)
	}
	rows.Close()
	got := strings.Join(privs, ",")
	if got != "INSERT,SELECT" && got != "SELECT,INSERT" {
		t.Fatalf("默认表权限 = %q, want SELECT,INSERT", got)
	}
}
