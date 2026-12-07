// 删除审批前端类型与确定性规则（任务包 reartex-agent-task-pack-v1 §7.6 / 卡
// AUTO-26）。
//
// 纪律（卡面 7.6 前端交互，逐条落点）：
//   - 按钮只有「确认这一次删除」和「拒绝」——绝不提供「今后自动允许删除」
//     （组件面硬编码两个动作，没有任何记忆/白名单通道）；
//   - 批量删除可合并一张卡，但必须列出完整、精确的目标清单——不允许通配符
//     （hasWildcardTarget 是确定性规则：通配形态在卡片上红色警示，绝不当
//     「精确目标」展示）；
//   - 用户不处理时默认过期，不执行删除（expiryLabel 给出剩余时间/已过期语义）；
//   - 用户拒绝后 agent 收到 DELETE_DENIED（服务端经任务会话镜像播报，见
//     server/delete_approvals_api.go notifyDeleteDenied；本文件的
//     describeDenialFeedback 是前端侧同口径反馈文案规则）。

export interface DeleteApproval {
  id: string;
  task_id: number;
  session_id: string;
  tool_name: string;
  target_refs: string[];
  action_payload: unknown;
  action_digest: string;
  reason: string;
  status: string;
  requested_at: string;
  expires_at: string;
  approved_by: string;
  approved_at: string | null;
  consumed_at: string | null;
  result_summary: string;
}

export interface DeleteApprovalList {
  approvals: DeleteApproval[];
}

export interface DeleteApprovalDecisionReceipt {
  approval_id: string;
  status: string;
}

// hasWildcardTarget 报告目标清单里是否出现通配形态（* ? [ ] { }，以及以
// glob 形态出现的 ** 路径）。卡面：「必须先列出完整、精确的目标清单，不能
// 使用通配符」——命中即不满足展示纪律，卡片必须红色警示且不得以「精确目标」
// 名义展示。空清单同样视为不精确（没有目标 = 没有可确认的删除范围）。
export function hasWildcardTarget(targets: string[] | null | undefined): boolean {
  if (!targets || targets.length === 0) return true;
  return targets.some((t) => /[*?[\]{}]/.test(t));
}

// summarizeTargets 截取展示清单：卡片完整列出前 max 条，其余以「另有 N 个
// 目标」计数呈现（完整清单永远不被折叠隐藏——折叠的是展示密度，不是清单）。
export function summarizeTargets(
  targets: string[] | null | undefined,
  max = 8,
): { shown: string[]; overflow: number; total: number } {
  const list = Array.isArray(targets) ? targets : [];
  return {
    shown: list.slice(0, Math.max(1, max)),
    overflow: Math.max(0, list.length - Math.max(1, max)),
    total: list.length,
  };
}

// describeDenialFeedback 构造拒绝后的前端反馈文案（与后端会话镜像播报同口径
// ——DELETE_DENIED + 删除未执行 + 继续非删除工作的指引）。
export function describeDenialFeedback(tool: string, targets: string[] | null | undefined): string {
  const list = Array.isArray(targets) ? targets : [];
  const scope = list.length > 0 ? `${tool} → ${list.join(", ")}` : tool;
  return `DELETE_DENIED：${scope} 的删除已被拒绝。删除未执行；请继续其他非删除工作，并在报告中标注该删除未执行。`;
}

// expiryLabel 给出审批的默认过期语义文案（卡面：用户不处理时默认过期，不
// 执行删除；主任务其他部分可继续）。nowMs 可注入（测试钉时刻）。
export function expiryLabel(expiresAt: string, nowMs?: number): string {
  const exp = Date.parse(expiresAt);
  if (Number.isNaN(exp)) return "过期时间未知（未处理将默认过期，删除不会执行）";
  const now = typeof nowMs === "number" ? nowMs : Date.now();
  const remainMs = exp - now;
  if (remainMs <= 0) return "已过期（删除不会执行）";
  const remainMin = Math.ceil(remainMs / 60000);
  if (remainMin >= 60) {
    const h = Math.floor(remainMin / 60);
    const m = remainMin % 60;
    return `剩余 ${h} 小时 ${m} 分钟（不处理将默认过期，删除不会执行）`;
  }
  return `剩余 ${remainMin} 分钟（不处理将默认过期，删除不会执行）`;
}
