// UPDATE-SSE-RECOVER-1：静态护栏——SSE onerror 不得无条件永久关闭进度流。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const src = fs.readFileSync(
  path.resolve(__dirname, "../src/app/(main)/system/settings/_components/update-card.tsx"),
  "utf8",
);
const onerror = src.slice(src.indexOf("es.onerror ="), src.indexOf("return es;"));
assert.ok(!onerror.includes("es.close()\n"), "onerror 不应立即无条件关闭（应允许 EventSource 自动重连）");
assert.ok(onerror.includes("setTimeout") && onerror.includes("waitForNewVersion"), "持续失联应有宽限期兜底");
console.log("UPDATE-SSE-RECOVER-1 静态护栏通过");
