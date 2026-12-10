import { ApprovalRecords } from "@/components/approval-records";

import { InterceptNav } from "../_components/intercept-nav";

export default function ApprovalsPage() {
  return (
    <div className="flex min-w-0 flex-1 flex-col p-4 sm:p-6">
      <div className="mb-4">
        <InterceptNav current="approvals" />
      </div>
      <ApprovalRecords />
    </div>
  );
}
