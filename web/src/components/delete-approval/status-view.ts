// 删除审批展示口径与真实执行状态映射（AUTO-50）。
//
// 纪律（组件与测试共用这一份纯逻辑，零依赖）：
//   - 「批准 ≠ 执行」：只有 consumed（闸门核销成功）才代表那一次执行被放行；
//     approved / queued / executing 都不是「已执行」；
//   - 八值状态逐一映射；未知状态一律按「未执行 + 不可裁决」处理（fail-safe）；
//   - 台账 action_payload 是**脱敏视图**，而 action_digest 算在**原始入参**上
//     ⇒ 展示面必须显式标注口径，并同时展示完整 digest 供核对（方案 B）。

export type DeleteApprovalStatusValue =
  | "pending"
  | "approved"
  | "denied"
  | "expired"
  | "queued"
  | "executing"
  | "consumed"
  | "failed";

export interface DeleteApprovalStatusView {
  /** 台账里的原始状态值（未知状态原样保留，不猜测）。 */
  status: string;
  /** 徽标文案：自带「是否已执行」语义，不靠颜色传达。 */
  label: string;
  /** 是否代表闸门已核销并放行过这一次执行（只有 consumed 为 true）。 */
  executed: boolean;
  /** 是否还允许人工裁决（只有 pending 为 true）。 */
  actionable: boolean;
  /** 一句话真实执行状态说明。 */
  detail: string;
}

export const DELETE_APPROVAL_STATUSES: readonly DeleteApprovalStatusValue[] = [
  "pending",
  "approved",
  "denied",
  "expired",
  "queued",
  "executing",
  "consumed",
  "failed",
];

const VIEWS: Record<string, DeleteApprovalStatusView> = {
  pending: {
    status: "pending",
    label: "待确认（未执行）",
    executed: false,
    actionable: true,
    detail: "尚未裁决，删除未执行。",
  },
  approved: {
    status: "approved",
    label: "已批准（未执行）",
    executed: false,
    actionable: false,
    detail: "已批准但尚未入队，删除未执行。",
  },
  denied: {
    status: "denied",
    label: "已拒绝（未执行）",
    executed: false,
    actionable: false,
    detail: "操作者已拒绝，删除未执行。",
  },
  expired: {
    status: "expired",
    label: "已过期（未执行）",
    executed: false,
    actionable: false,
    detail: "审批已过期作废，删除未执行。",
  },
  queued: {
    status: "queued",
    label: "已入队（未执行）",
    executed: false,
    actionable: false,
    detail: "已批准并入队，等待执行器认领；删除未执行。",
  },
  executing: {
    status: "executing",
    label: "执行器已认领（未核销）",
    executed: false,
    actionable: false,
    detail: "执行器已认领，闸门尚未核销；核销成功才算放行这一次。",
  },
  consumed: {
    status: "consumed",
    label: "已核销（已放行这一次）",
    executed: true,
    actionable: false,
    detail: "闸门已核销一次性凭证并放行这一次执行。",
  },
  failed: {
    status: "failed",
    label: "执行失败（未放行）",
    executed: false,
    actionable: false,
    detail: "执行未完成或未通过核销，凭证已销毁，不自动重试。",
  },
};

/** statusView 按台账状态给出展示口径；未知状态按「未执行 + 不可裁决」处理。 */
export function statusView(status: string): DeleteApprovalStatusView {
  const known = VIEWS[status];
  if (known !== undefined) {
    return known;
  }
  return {
    status,
    label: "未知状态（按未执行处理）",
    executed: false,
    actionable: false,
    detail: "台账状态不在八值之内：按未执行、不可裁决处理，请以台账为准。",
  };
}

/** 展示 payload 的口径标注（组件固定渲染，不折叠、不隐藏）。 */
export const REDACTED_VIEW_NOTE =
  "以下为脱敏视图，仅供核对：值内嵌的秘密（口令、令牌、私钥块等）已被不可逆替换，" +
  "因此它不是被授权的内容，也无法据此复算 digest。授权以 digest 为准（下方为完整 digest）。";

/** 不可逆提示 + 「批准 ≠ 执行」的真实承诺（不承诺执行器尚未接线的能力）。 */
export const APPROVAL_NOT_EXECUTION_NOTE =
  "删除不可逆。批准 ≠ 执行：批准只登记这一条 digest 的一次性审批并入队，不会立即执行任何删除；" +
  "是否已执行以台账状态为准——只有 consumed 表示闸门核销并放行过这一次。";
