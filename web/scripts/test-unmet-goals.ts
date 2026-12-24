// UNMET-GOALS-ERR-1：前端须显式展示未达成目标读取失败，不得隐藏成「全部达成」。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const tab = fs.readFileSync(
  path.resolve(__dirname, "../src/app/(main)/function/tasks/detail/_tabs/overview-tab.tsx"),
  "utf8",
);
assert.ok(tab.includes("task?.unmet_goals_error"), "缺少未达成目标读取失败提示");
console.log("UNMET-GOALS-ERR-1 静态护栏通过");
