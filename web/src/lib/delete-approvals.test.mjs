// 删除审批前端纯函数测试（node:test + node:assert/strict；web 无 jest/vitest，
// 本仓库 web 侧测试纪律 = *.test.mjs + node --test）。确定性腿，不碰网络。

import { describeDenialFeedback, expiryLabel, hasWildcardTarget, summarizeTargets } from "./delete-approvals.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("hasWildcardTarget 拒绝通配与空清单", () => {
  assert.equal(hasWildcardTarget(["/tmp/a", "/tmp/b"]), false);
  assert.equal(hasWildcardTarget(["/tmp/*"]), true);
  assert.equal(hasWildcardTarget(["**/build"]), true);
  assert.equal(hasWildcardTarget(["data?.csv"]), true);
  assert.equal(hasWildcardTarget(["logs/[a-z]*"]), true);
  assert.equal(hasWildcardTarget(["x{1,2}"]), true);
  assert.equal(hasWildcardTarget([]), true, "空清单=没有可确认的精确范围");
  assert.equal(hasWildcardTarget(null), true);
  assert.equal(hasWildcardTarget(undefined), true);
});

test("summarizeTargets 截取展示并计数溢出", () => {
  const ten = Array.from({ length: 10 }, (_, i) => `/tmp/t${i}`);
  const r = summarizeTargets(ten, 8);
  assert.equal(r.total, 10);
  assert.equal(r.shown.length, 8);
  assert.equal(r.overflow, 2);
  assert.deepEqual(summarizeTargets(["/tmp/only"], 8), {
    shown: ["/tmp/only"],
    overflow: 0,
    total: 1,
  });
  assert.equal(summarizeTargets(null).total, 0);
  assert.equal(summarizeTargets(["a", "b", "c"], 0).shown.length, 1, "max 下限 1");
});

test("describeDenialFeedback 同口径 DELETE_DENIED 文案", () => {
  const s = describeDenialFeedback("shell", ["/tmp/stale-1", "/tmp/stale-2"]);
  assert.ok(s.includes("DELETE_DENIED"));
  assert.ok(s.includes("shell"));
  assert.ok(s.includes("/tmp/stale-1, /tmp/stale-2"));
  assert.ok(s.includes("删除未执行"));
  const bare = describeDenialFeedback("delete_file", []);
  assert.ok(bare.includes("delete_file"));
  assert.ok(!bare.includes("→"));
});

test("expiryLabel 剩余/已过期/非法时刻三态", () => {
  const now = Date.parse("2026-12-08T12:00:00Z");
  assert.match(expiryLabel("2026-12-08T12:10:00Z", now), /剩余 10 分钟/);
  assert.match(expiryLabel("2026-12-08T12:00:30Z", now), /剩余 1 分钟/, "向上取整");
  assert.match(expiryLabel("2026-12-08T13:30:00Z", now), /剩余 1 小时 30 分钟/);
  assert.match(expiryLabel("2026-12-08T11:59:00Z", now), /已过期（删除不会执行）/, "已过期不执行");
  assert.match(expiryLabel("2026-12-08T12:00:00Z", now), /已过期（删除不会执行）/, "到点即过期");
  assert.match(expiryLabel("not-a-time", now), /过期时间未知/);
});
