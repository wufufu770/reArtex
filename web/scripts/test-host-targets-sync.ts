// HOST-TARGETS-GET-1：宿主授权集合保存后必须即时刷新徽标，不再等页面重载。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const src = fs.readFileSync(
  path.resolve(__dirname, "../src/app/(main)/function/tasks/detail/_tabs/biz-tab.tsx"),
  "utf8",
);
assert.ok(src.includes("setHostTargets(parsed)"), "保存后未刷新 hostTargets 徽标");
assert.ok(src.includes("setHostTargets(targets);"), "加载时未回显 hostTargets");
console.log("HOST-TARGETS-GET-1 静态护栏通过");
