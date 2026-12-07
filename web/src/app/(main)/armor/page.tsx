import { ArmorPanel } from "@/components/armor-panel";

// 破甲独立页。原来这类开关混在系统配置里，看不出是「三层防线」的一整套机制；
// 抽成独立页后三层的计数、词表改写预览、拒答样本回看都在同一屏。
export default function ArmorPage() {
  return (
    <div className="space-y-4 p-4 md:p-6">
      <div>
        <h1 className="text-xl font-semibold">破甲</h1>
        <p className="text-sm text-muted-foreground">
          处理模型对攻防类请求的拒答：词表改写 → 拒答嗅探重试 → 兜底模型。
        </p>
      </div>
      <ArmorPanel />
    </div>
  );
}
