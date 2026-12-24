// ASK-TIMEOUT-INHERIT-1：静态护栏——未显式配置 merged_gate 时保存不得物化覆盖。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const page = fs.readFileSync(path.resolve(__dirname, "../src/app/(main)/system/intercept/page.tsx"), "utf8");
assert.ok(page.includes("mergedConfigured"), "缺少 configured 判定");
assert.ok(
  page.includes("...(mergedConfigured") && page.includes("sources: { merged_gate:"),
  "保存时必须按 configured 条件提交 merged_gate",
);
assert.ok(page.includes("merged_gate: { clear: true }"), "缺少恢复继承入口");
console.log("ASK-TIMEOUT-INHERIT-1 静态护栏通过");
