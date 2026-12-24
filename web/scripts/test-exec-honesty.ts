// EXEC-HONESTY-1：静态护栏——执行画像的运行期诚实提示与 PREPARING 语义提示
// 必须存在于对应 UI 组件，防止后续回归把「画像」误读成「运行时约束」。
// 纯 node assert + fs，零外部依赖。

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const root = path.resolve(__dirname, "../src");
const overview = fs.readFileSync(path.join(root, "app/(main)/function/tasks/detail/_tabs/overview-tab.tsx"), "utf8");
const supervisor = fs.readFileSync(
  path.join(root, "app/(main)/control-center/_components/supervisor-card.tsx"),
  "utf8",
);

assert.ok(overview.includes("不直接改变引擎的并发、轮次或超时上限"), "执行深度/拓扑的画像说明缺失");
assert.ok(
  supervisor.includes('data?.state === "PREPARING"') && supervisor.includes("不代表任务正在执行"),
  "PREPARING 长时间停留的诚实提示缺失",
);
console.log("EXEC-HONESTY-1 静态护栏通过（画像说明 + PREPARING 语义提示均存在）");
