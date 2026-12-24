// HOST-TARGETS-ERR-UI-1：宿主授权 GET 失败必须展示错误并禁用保存，不得回退成空集合。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const src = fs.readFileSync(
  path.resolve(__dirname, "../src/app/(main)/function/tasks/detail/_tabs/biz-tab.tsx"),
  "utf8",
);
assert.ok(!src.includes("api.taskHostTargets(taskId).catch(() => ({ targets: [] }))"), "不得再吞掉 GET 失败");
assert.ok(src.includes("setHostTargetsError("), "缺少错误状态");
assert.ok(src.includes("disabled={!hostDirty || Boolean(hostTargetsError)}"), "失败时必须禁用保存");
console.log("HOST-TARGETS-ERR-UI-1 静态护栏通过");
