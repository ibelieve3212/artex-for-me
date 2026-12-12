import {
  Activity,
  Ban,
  BellRing,
  Bot,
  Brain,
  Bug,
  ClipboardList,
  FolderOpen,
  FolderSync,
  HardDrive,
  LayoutDashboard,
  type LucideIcon,
  MessageSquare,
  Network,
  Plug,
  Radio,
  RadioTower,
  ScrollText,
  Settings2,
  ShieldAlert,
  SquareTerminal,
  Swords,
  BookOpen,
  Crosshair,
  Sparkles,
  Target,
  Terminal,
  Wrench,
} from "lucide-react";

export type NavBadge = "new" | "soon";

export interface NavSubItem {
  id: string;
  title: string;
  url: string;
  icon?: LucideIcon;
  badge?: NavBadge;
  disabled?: boolean;
  newTab?: boolean;
}

interface NavItemBase {
  id: string;
  title: string;
  icon?: LucideIcon;
  badge?: NavBadge;
  disabled?: boolean;
  newTab?: boolean;
}

export interface NavMainLinkItem extends NavItemBase {
  url: string;
  subItems?: never;
}

export interface NavMainParentItem extends NavItemBase {
  subItems: NavSubItem[];
}

export type NavMainItem = NavMainLinkItem | NavMainParentItem;

export interface NavGroup {
  id: number;
  label?: string;
  items: NavMainItem[];
}

export const sidebarItems: NavGroup[] = [
  {
    id: 1,
    label: "功能",
    items: [
      { id: "dashboard", title: "仪表盘", url: "/dashboard", icon: LayoutDashboard },
      { id: "chat", title: "对话", url: "/chat", icon: MessageSquare },
      { id: "tasks", title: "任务", url: "/function/tasks", icon: Target },
      { id: "findings", title: "发现", url: "/function/findings", icon: Bug },
      { id: "traffic", title: "流量", url: "/function/traffic", icon: Activity },
      { id: "commands", title: "工具执行", url: "/function/commands", icon: Terminal },
      { id: "llm-records", title: "LLM 录制", url: "/function/llm-records", icon: Radio },
      { id: "assets", title: "资产", url: "/function/assets", icon: Network },
      { id: "sync", title: "资产同步", url: "/function/sync", icon: FolderSync },
      { id: "workspace", title: "工作空间", url: "/function/workspace", icon: FolderOpen },
      // WebShell 管理 / 内置 C2：从改版移植的两块运维面（人工登记的马 + 自建监听器）。
      { id: "webshell", title: "Shell 管理", url: "/webshell", icon: SquareTerminal },
      { id: "c2", title: "C2 后门", url: "/c2", icon: RadioTower },
    ],
  },
  {
    // 知识库组：与改版同样的四项。前两项是移植来的（武器库 / CVE 语料），
    // 后两项本来就在「系统」组里，移过来让"知识"这一类的入口聚在一起。
    id: 3,
    label: "知识库",
    items: [
      { id: "kb", title: "武器库（知识库）", url: "/system/kb", icon: Crosshair },
      { id: "cve", title: "CVE 语料", url: "/system/cve", icon: BookOpen },
      { id: "skills", title: "技能库", url: "/system/skills", icon: Sparkles },
      { id: "tools", title: "工具", url: "/system/tools", icon: Wrench },
    ],
  },
  {
    id: 2,
    label: "系统",
    items: [
      { id: "llm", title: "LLM", url: "/system/llm", icon: Brain },
      { id: "agents", title: "Agent", url: "/system/agents", icon: Bot },
      { id: "mcp", title: "MCP", url: "/system/mcp", icon: Plug },
      { id: "notify", title: "通知推送", url: "/system/notify", icon: BellRing },
      { id: "armor", title: "破甲", url: "/armor", icon: Swords },
      { id: "intercept", title: "拦截规则", url: "/system/intercept", icon: ShieldAlert },
      { id: "asset-intercept", title: "资产拦截", url: "/system/intercept/assets", icon: Ban },
      { id: "approvals", title: "审批记录", url: "/system/intercept/approvals", icon: ClipboardList },
      { id: "logs", title: "日志", url: "/system/logs", icon: ScrollText },
      // 空间清理：工作区回收的人工入口。判定与自动清理共用同一套白名单，
      // 放在系统组里是因为它动的是磁盘，不是任务数据。
      { id: "storage", title: "空间清理", url: "/storage", icon: HardDrive },
      { id: "settings", title: "系统配置", url: "/system/settings", icon: Settings2 },
    ],
  },
];
