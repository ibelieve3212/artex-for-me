import { ApprovalRecords } from "@/components/approval-records";
import { PendingScopePanel } from "@/components/pending-scope-panel";

export default function ApprovalsPage() {
  return (
    <div className="flex min-w-0 flex-1 flex-col gap-5 p-4 sm:p-6">
      <PendingScopePanel />
      <ApprovalRecords />
    </div>
  );
}
