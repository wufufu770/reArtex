// 删除审批展示口径与状态映射测试（ts-node 跑，零依赖；形态同 test-chat-mentions.ts）。
//
// 钉住的是承诺不是实现细节：
//   - 八值状态各自显示什么；approved 绝不显示为「已执行」；
//   - 未知状态 fail-safe（未执行 + 不可裁决）；
//   - 脱敏视图的口径标注与「批准 ≠ 执行」文案必须存在且不提「将被放行」这类
//     在执行器未接线前不成立的承诺。

import {
  APPROVAL_NOT_EXECUTION_NOTE,
  DELETE_APPROVAL_STATUSES,
  REDACTED_VIEW_NOTE,
  statusView,
} from "../src/components/delete-approval/status-view";
import assert from "node:assert/strict";

// ---- 八值齐全 ----
assert.deepEqual(
  [...DELETE_APPROVAL_STATUSES].sort(),
  ["approved", "consumed", "denied", "executing", "expired", "failed", "pending", "queued"],
  "状态映射必须覆盖八值",
);

// ---- 只有 consumed 代表闸门核销放行过这一次 ----
assert.equal(statusView("pending").executed, false);
assert.equal(statusView("approved").executed, false, "approved 不等于 executed");
assert.equal(statusView("queued").executed, false, "queued 不等于 executed");
assert.equal(statusView("executing").executed, false, "executing 未核销，不等于 executed");
assert.equal(statusView("denied").executed, false);
assert.equal(statusView("expired").executed, false);
assert.equal(statusView("failed").executed, false);
assert.equal(statusView("consumed").executed, true, "只有 consumed 代表已放行这一次");

// ---- 徽标文案自带执行语义（不靠颜色传达）----
assert.match(statusView("approved").label, /未执行/);
assert.match(statusView("queued").label, /未执行/);
assert.match(statusView("executing").label, /未核销/);
assert.match(statusView("consumed").label, /已放行/);
assert.match(statusView("failed").label, /未放行/);

// ---- 只有 pending 可裁决 ----
for (const s of DELETE_APPROVAL_STATUSES) {
  assert.equal(statusView(s).actionable, s === "pending", `${s} 的可裁决性错误`);
}

// ---- 未知状态 fail-safe ----
const unknown = statusView("weird_state");
assert.equal(unknown.status, "weird_state", "未知状态原样保留，不猜测");
assert.equal(unknown.executed, false);
assert.equal(unknown.actionable, false);
assert.match(unknown.label, /未知状态/);

// ---- 展示口径标注（方案 B）：必须点明「脱敏视图 / 不是被授权内容 / 以 digest 为准」----
assert.match(REDACTED_VIEW_NOTE, /脱敏视图/);
assert.match(REDACTED_VIEW_NOTE, /不是被授权的内容/);
assert.match(REDACTED_VIEW_NOTE, /digest/);

// ---- 未兑现承诺的文案已改写：不再出现「将被放行」----
assert.match(APPROVAL_NOT_EXECUTION_NOTE, /批准 ≠ 执行/);
assert.ok(!APPROVAL_NOT_EXECUTION_NOTE.includes("将被放行"), "执行器未接线前不得承诺「一次执行将被放行」");
assert.match(APPROVAL_NOT_EXECUTION_NOTE, /consumed/);

console.log("delete-approval 展示口径与状态映射测试通过");
