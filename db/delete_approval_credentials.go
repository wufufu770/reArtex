package db

// 删除审批回放凭证（AUTO-56 / 0.18.25）：**原始入参**的短期密文 + TTL + 销毁。
//
// 缺口：台账 delete_approvals.action_payload 存的是**脱敏后**的 payload（db 层按
// secretKeyMarkers 键名递归脱敏），原始入参没有落库 ⇒ 宿主回放执行器（AUTO-49）
// 无法据此重放那一次工具调用。本层补上「写入 / 读取 / 销毁」三个 db 侧接口，
// **不接宿主调用方**（回放执行器属 AUTO-49）。
//
// 口径纪律：
//   - 存储：独立窄表 delete_approval_credentials（db/schema_delete_approval_credentials.sql），
//     approval_id 主键 + REFERENCES delete_approvals(id) ON DELETE CASCADE（它是审批的
//     子表）；只存密文，**任何情况下都不落明文**（不落库、不进日志、不进审计 payload、
//     不进错误信息）；
//   - 加密：db/crypto.go 的包内私有 encryptSecret/decryptSecret（AES-256-GCM，
//     Tier-0 只调用不修改）⇒ 读写代码必须留在 db 包内；
//   - AAD：绑定本行标识 "delete-approval-credential:" + approval_id ⇒ 把 A 行密文挪到
//     B 行、换主密钥、篡改密文一律解不开；
//   - TTL：凭证 expires_at 取审批单的 expires_at（**不晚于**审批）；读取用库内 now()
//     判定，过期凭证不可读；
//   - 销毁：consumed / denied / expired 三种终态翻面时，与状态翻面**同一条语句**
//     （CTE）把 ciphertext 置 NULL 并记 destroyed_at —— 原子，不存在「已核销但凭证
//     还在」；重复销毁幂等；
//   - 主密钥不可用：**不降级为明文**。建单路径不写凭证行、审批单照常创建（既有建单
//     行为不回归）；读取侧一律报错（回放 fail-closed）。
//
// 与 AUTO-48/49/50 的边界：本层不改脱敏口径、不改 digest 口径、不加 scope_version 列、
// 不扩状态 CHECK、不实现回放执行器。

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/config"
)

//go:embed schema_delete_approval_credentials.sql
var deleteApprovalCredentialsSchemaSQL string

// deleteApprovalCredentialsSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var deleteApprovalCredentialsSchemaReady sync.Map

// ErrDeleteApprovalCredentialUnavailable 标记「回放凭证取不到」这一类业务性失败
// （不存在 / 已销毁 / 已过期 / 主密钥不可用 / 密文解不开）。回放侧据此 fail-closed
// 拒绝执行，**不得**当作空入参继续。
var ErrDeleteApprovalCredentialUnavailable = errors.New("删除审批回放凭证不可用（不存在/已销毁/已过期/主密钥不可用/无法解密）")

// DeleteApprovalCredentialDestroyReason 是销毁原因的封闭枚举（落 destroy_reason 列，
// 不含任何入参内容）。
type DeleteApprovalCredentialDestroyReason string

const (
	DeleteApprovalCredentialDestroyedConsumed DeleteApprovalCredentialDestroyReason = "consumed"
	DeleteApprovalCredentialDestroyedDenied   DeleteApprovalCredentialDestroyReason = "denied"
	DeleteApprovalCredentialDestroyedExpired  DeleteApprovalCredentialDestroyReason = "expired"
	DeleteApprovalCredentialDestroyedManual   DeleteApprovalCredentialDestroyReason = "manual"
	// DeleteApprovalCredentialDestroyedFailed 是 AUTO-57 补的枚举值：执行腿失败
	// （凭证不可用 / 闸门或许可拒绝 / 落账未核销 / executing 滞留到期）翻 failed 时
	// 与状态翻面同语句销毁凭证，杜绝二次使用。列上没有 CHECK 约束（见
	// db/schema_delete_approval_credentials.sql），无需迁移。
	DeleteApprovalCredentialDestroyedFailed DeleteApprovalCredentialDestroyReason = "failed"
)

// validDeleteApprovalCredentialDestroyReason 报告 r 是否封闭枚举之一（空串不合法）。
func validDeleteApprovalCredentialDestroyReason(r DeleteApprovalCredentialDestroyReason) bool {
	switch r {
	case DeleteApprovalCredentialDestroyedConsumed, DeleteApprovalCredentialDestroyedDenied,
		DeleteApprovalCredentialDestroyedExpired, DeleteApprovalCredentialDestroyedManual,
		DeleteApprovalCredentialDestroyedFailed:
		return true
	}
	return false
}

// deleteApprovalCredentialAADPrefix 是凭证密文的 AAD 前缀。
const deleteApprovalCredentialAADPrefix = "delete-approval-credential:"

// deleteApprovalCredentialAAD 返回绑定本行标识的 AAD（approval_id）。密文挪到另一
// approval_id 的行上时 AAD 不匹配 ⇒ 解不开。
func deleteApprovalCredentialAAD(approvalID string) string {
	return deleteApprovalCredentialAADPrefix + approvalID
}

// EnsureDeleteApprovalCredentialsSchema 幂等补上回放凭证表 DDL。启动期用迁移连接调用；
// 运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsureDeleteApprovalCredentialsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalCredentialsSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(deleteApprovalCredentialsSchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批回放凭证 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	deleteApprovalCredentialsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// sealDeleteApprovalCredential 是**建单路径**用的加密：把原始入参封成密文。
//
// 返回空串表示「本次不写凭证行」——原始入参为空，或主密钥不可用（未配置 / 读取失败），
// 或加密本身失败。**绝不降级为明文**：主密钥不可用时宁可没有凭证（回放侧 fail-closed），
// 也不把明文写进库；建单本身照常成功（既有建单行为不回归）。
func sealDeleteApprovalCredential(approvalID string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	key, err := config.MasterKey()
	if err != nil || len(key) == 0 {
		return ""
	}
	cipher, err := encryptSecret(string(raw), key, deleteApprovalCredentialAAD(approvalID))
	if err != nil {
		return ""
	}
	return cipher
}

// destroyCredentialsForFlipped 返回终态翻面语句里「同语句销毁凭证」的 CTE 片段：
// 依赖调用方语句里的 flipped CTE（本次翻面的审批行）。
//
// reason 必须来自封闭枚举（调用点全部传常量），这里仍做白名单校验后才内联字面量
// —— SQL 里不引入额外占位符，避免打乱既有绑定参数的序号。销毁幂等：
// destroyed_at IS NULL 是前置条件，已销毁的行不会被二次改写（原因与时间保持首次值）。
func destroyCredentialsForFlipped(reason DeleteApprovalCredentialDestroyReason) (string, error) {
	if !validDeleteApprovalCredentialDestroyReason(reason) {
		return "", fmt.Errorf("非法凭证销毁原因 %q", string(reason))
	}
	return `destroyed AS (
	    UPDATE delete_approval_credentials c
	       SET ciphertext = NULL, destroyed_at = now(), destroy_reason = '` + string(reason) + `'
	      FROM flipped f
	     WHERE c.approval_id = f.id AND c.destroyed_at IS NULL
	    RETURNING c.approval_id
	)`, nil
}

// SaveDeleteApprovalCredential 为一条**仍在途**（pending/approved 且未过期）的审批写入
// 回放凭证（原始入参密文）。建单路径由 CreateDeleteApproval 内部完成，本函数是给
// db 侧补写用的严格入口：**主密钥不可用即报错**（不静默跳过、不降级明文）。
//
// 约束（全部 fail-closed）：
//   - 审批不存在 / 已终态 / 已过期 ⇒ 不写，报错；
//   - 凭证行已存在（无论存活还是已销毁）⇒ 不覆盖、不复活，报错；
//   - 凭证 expires_at 取审批单的 expires_at（不晚于审批）。
func (d *DB) SaveDeleteApprovalCredential(ctx context.Context, approvalID string, raw json.RawMessage) error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(approvalID) == "" {
		return fmt.Errorf("%w: approval_id 为空", ErrDeleteApprovalCredentialUnavailable)
	}
	if len(raw) == 0 {
		return fmt.Errorf("%w: 原始入参为空，无可写凭证", ErrDeleteApprovalCredentialUnavailable)
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return err
	}
	key, err := config.MasterKey()
	if err != nil {
		return fmt.Errorf("读主密钥失败，回放凭证不落库（不降级为明文）: %w", err)
	}
	if len(key) == 0 {
		return errors.New("未配置主密钥（ARTEX_MASTER_KEY_FILE）：回放凭证不落库（不降级为明文）")
	}
	cipher, err := encryptSecret(string(raw), key, deleteApprovalCredentialAAD(approvalID))
	if err != nil {
		return fmt.Errorf("加密回放凭证失败: %w", err)
	}
	if cipher == "" {
		return fmt.Errorf("%w: 加密结果为空", ErrDeleteApprovalCredentialUnavailable)
	}
	res, err := d.ExecContext(ctx,
		`INSERT INTO delete_approval_credentials (approval_id, ciphertext, expires_at)
		 SELECT a.id, $2, a.expires_at
		   FROM delete_approvals a
		  WHERE a.id = $1 AND a.status IN ('pending','approved') AND a.expires_at > now()
		 ON CONFLICT (approval_id) DO NOTHING`,
		approvalID, cipher)
	if err != nil {
		return fmt.Errorf("写入回放凭证失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读回放凭证写入行数: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: 审批不存在/已终态/已过期，或凭证行已存在（不覆盖、不复活）",
			ErrDeleteApprovalCredentialUnavailable)
	}
	return nil
}

// DeleteApprovalReplayCredential 读回放凭证（**明文原始入参**）。只给宿主回放路径用
// （AUTO-49），本卡不接调用方。
//
// fail-closed 清单（任何一条都返回错误，**不返回空串、不返回部分数据**）：
//   - 数据库未装配 / DDL 未就位；
//   - approval_id 为空；
//   - 凭证行不存在（建单时主密钥不可用、原始入参为空、或该单建于本卡之前）；
//   - 凭证已销毁（consumed / denied / expired 终态翻面时已销毁）；
//   - 凭证已过期（expires_at <= now()，库内时钟）；
//   - 主密钥不可用（未配置 / 读取失败）；
//   - 密文解不开（AAD 不匹配＝密文被挪到别的 approval_id、主密钥已换、密文被篡改）。
func (d *DB) DeleteApprovalReplayCredential(ctx context.Context, approvalID string) (json.RawMessage, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(approvalID) == "" {
		return nil, fmt.Errorf("%w: approval_id 为空", ErrDeleteApprovalCredentialUnavailable)
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return nil, err
	}
	var cipher sql.NullString
	var destroyed, alive bool
	err := d.QueryRowContext(ctx,
		`SELECT ciphertext, destroyed_at IS NOT NULL, (expires_at > now())
		   FROM delete_approval_credentials WHERE approval_id=$1`, approvalID).
		Scan(&cipher, &destroyed, &alive)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: 凭证不存在（建单时未写：主密钥不可用/原始入参为空/该单早于本层）",
			ErrDeleteApprovalCredentialUnavailable)
	}
	if err != nil {
		return nil, fmt.Errorf("读回放凭证失败: %w", err)
	}
	if destroyed || !cipher.Valid || cipher.String == "" {
		return nil, fmt.Errorf("%w: 凭证已销毁", ErrDeleteApprovalCredentialUnavailable)
	}
	if !alive {
		return nil, fmt.Errorf("%w: 凭证已过期", ErrDeleteApprovalCredentialUnavailable)
	}
	key, err := config.MasterKey()
	if err != nil {
		return nil, fmt.Errorf("读主密钥失败，回放凭证不可解密: %w", err)
	}
	if len(key) == 0 {
		return nil, fmt.Errorf("%w: 未配置主密钥（ARTEX_MASTER_KEY_FILE），回放凭证不可解密",
			ErrDeleteApprovalCredentialUnavailable)
	}
	plain, err := decryptSecret(cipher.String, key, deleteApprovalCredentialAAD(approvalID))
	if err != nil {
		return nil, fmt.Errorf("%w: 密文解不开（AAD 不匹配/主密钥已换/密文被篡改）",
			ErrDeleteApprovalCredentialUnavailable)
	}
	if plain == "" {
		return nil, fmt.Errorf("%w: 凭证内容为空", ErrDeleteApprovalCredentialUnavailable)
	}
	return json.RawMessage(plain), nil
}

// DestroyDeleteApprovalCredential 销毁一条审批的回放凭证（密文置 NULL、记 destroyed_at
// 与原因）。幂等：凭证行不存在或已销毁时什么都不做且返回 nil。
//
// 终态翻面（consumed / denied / expired）走的是**同一条语句**的 CTE 版本（见
// destroyCredentialsForFlipped），本函数是给翻面之外的手工/兜底销毁用的独立入口。
func (d *DB) DestroyDeleteApprovalCredential(ctx context.Context, approvalID string, reason DeleteApprovalCredentialDestroyReason) error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(approvalID) == "" {
		return errors.New("销毁回放凭证需要 approval_id")
	}
	if !validDeleteApprovalCredentialDestroyReason(reason) {
		return fmt.Errorf("非法凭证销毁原因 %q", string(reason))
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return err
	}
	if _, err := d.ExecContext(ctx,
		`UPDATE delete_approval_credentials
		    SET ciphertext = NULL, destroyed_at = now(), destroy_reason = $2
		  WHERE approval_id = $1 AND destroyed_at IS NULL`,
		approvalID, string(reason)); err != nil {
		return fmt.Errorf("销毁回放凭证失败: %w", err)
	}
	return nil
}
