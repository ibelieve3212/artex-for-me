"use client";

import { ApprovalRecords } from "@/components/approval-records";
import { PendingScopePanel } from "@/components/pending-scope-panel";

export function InterceptTab({ taskId }: { taskId: string }) {
  return (
    <div className="flex flex-col gap-5">
      <PendingScopePanel key={`scope-${taskId}`} taskId={taskId} />
      <ApprovalRecords key={taskId} taskId={taskId} />
    </div>
  );
}
