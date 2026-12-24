// PERSONAL-FE-STATS-ERR-1：统计请求失败必须展示「读取失败」，不得回退成 0。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const src = fs.readFileSync(path.resolve(__dirname, "../src/app/(main)/function/personal/page.tsx"), "utf8");
assert.ok(src.includes("setStatsError(msg)"), "统计错误未记录");
assert.ok(src.includes('statsError ? "读取失败"'), "失败时未展示「读取失败」");
assert.ok(!src.includes('/exploration/findings/stats").catch(() => ({})'), "不得再吞掉统计错误并返回空对象");
console.log("PERSONAL-FE-STATS-ERR-1 静态护栏通过");
