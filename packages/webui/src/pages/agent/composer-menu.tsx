import { Check, ChevronDown, Gauge, Shield } from "lucide-react";
import { type ReactNode, useRef, useState } from "react";
import type { AgentReasoningCapability } from "@/lib/agent/model-readiness";
import {
  currentEffort,
  isThinkingUnset,
  THINKING_EFFORT_LABELS,
  THINKING_OFF_LABEL,
  THINKING_UNSET_LABEL,
  thinkingLabel,
  thinkingOptions,
} from "@/lib/agent/thinking";
import type { AgentPermission, AgentSettings } from "@/lib/agent/types";
import { cn } from "@/lib/utils";
import { useDismissable } from "./use-dismissable";
import { Z_INDEX } from "@/lib/z-index";

/** composer 控制条的浮层菜单外壳：胶囊触发器 + 向上弹出面板（点击外部/Escape 关闭）。 */
export interface MenuShellProps {
  icon: ReactNode;
  label: ReactNode;
  title?: string;
  disabled?: boolean;
  panelLabel: string;
  panelClassName?: string;
  children: (close: () => void) => ReactNode;
}

export function MenuShell({
  icon,
  label,
  title,
  disabled,
  panelLabel,
  panelClassName,
  children,
}: MenuShellProps) {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement>(null);

  useDismissable(open, () => setOpen(false), rootRef);

  return (
    <div ref={rootRef} className="relative">
      <button
        type="button"
        disabled={disabled}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((value) => !value)}
        title={title}
        className={cn(
          "inline-flex h-7 items-center gap-1.5 rounded-full border-0 bg-transparent px-2.5 text-2xs text-muted-foreground transition-colors",
          "enabled:hover:bg-wash enabled:hover:text-foreground enabled:active:bg-wash outline-none focus-visible:bg-wash focus-visible:text-foreground disabled:cursor-not-allowed disabled:opacity-50",
          open && "bg-wash text-foreground",
        )}
      >
        {icon}
        <span className="max-w-[130px] truncate">{label}</span>
        <ChevronDown className="h-3.5 w-3.5 shrink-0 opacity-60" />
      </button>

      {open ? (
        <div
          role="menu"
          aria-label={panelLabel}
          className={cn(
            Z_INDEX.multiSelectPanel,
            "absolute bottom-[calc(100%+6px)] left-0 w-[min(280px,86vw)] overflow-hidden rounded-xl border border-border bg-popover p-1 shadow-lg",
            panelClassName,
          )}
        >
          {children(() => setOpen(false))}
        </div>
      ) : null}
    </div>
  );
}

function MenuOption({
  selected,
  disabled,
  label,
  hint,
  onClick,
}: {
  selected: boolean;
  disabled?: boolean;
  label: string;
  hint?: string;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      role="menuitemradio"
      disabled={disabled}
      aria-checked={selected}
      onClick={onClick}
      className="flex w-full items-start gap-2 rounded-lg px-2.5 py-1.5 text-left transition-colors hover:bg-wash focus-visible:bg-wash"
    >
      <Check
        className={cn(
          "mt-0.5 h-3.5 w-3.5 shrink-0 text-rose",
          !selected && "opacity-0",
        )}
      />
      <span className="min-w-0">
        <span
          className={cn(
            "block text-xs leading-5",
            selected && "font-medium text-rose",
          )}
        >
          {label}
        </span>
        {hint ? (
          <span className="block text-2xs leading-4 text-muted-foreground">
            {hint}
          </span>
        ) : null}
      </span>
    </button>
  );
}

/** ---- 权限控制：计划模式（并行开关）+ 三档审批频繁程度 ---- */

export type PermissionLevel = "confirm" | "auto" | "full";

const PERMISSION_LEVELS: Record<PermissionLevel, {
  value: PermissionLevel;
  label: string;
  hint: string;
  allowSave: AgentPermission;
  allowLiveTest: AgentPermission;
  allowDelete: AgentPermission;
}> = {
  confirm: {
    value: "confirm",
    label: "变更前确认",
    hint: "每次写入、出站与删除都先询问",
    allowSave: "ask",
    allowLiveTest: "ask",
    allowDelete: "ask",
  },
  auto: {
    value: "auto",
    label: "自动编辑",
    hint: "自动保存修改，真实出站与删除仍需确认",
    allowSave: "always",
    allowLiveTest: "ask",
    allowDelete: "ask",
  },
  full: {
    value: "full",
    label: "完全控制",
    hint: "全部自动执行，无需确认",
    allowSave: "always",
    allowLiveTest: "always",
    allowDelete: "always",
  },
};

function levelFromSettings(settings: AgentSettings): PermissionLevel {
  if (
    settings.allowSave === "always" &&
    settings.allowLiveTest === "always" &&
    settings.allowDelete === "always"
  )
    return "full";
  if (settings.allowSave === "always") return "auto";
  return "confirm";
}

export function PermissionMenu({
  settings,
  disabled,
  onChange,
}: {
  settings: AgentSettings;
  disabled?: boolean;
  onChange: (patch: { settings: Partial<AgentSettings> }) => void;
}) {
  const planMode = !!settings.planMode;
  const level = levelFromSettings(settings);
  const levelLabel = PERMISSION_LEVELS[level].label;

  return (
    <MenuShell
      icon={
        <Shield
          className={cn(
            "h-3.5 w-3.5 shrink-0",
            planMode ? "text-amber" : "text-muted-foreground",
          )}
        />
      }
      label={
        planMode ? <span className="text-amber">计划模式</span> : levelLabel
      }
      title="权限控制：审批频繁程度与计划模式"
      panelLabel="权限控制"
      disabled={disabled}
    >
      {() => (
        <>
          <MenuOption
            disabled={disabled}
            selected={planMode}
            label="计划模式"
            hint="先形成方案，确认后才执行修改"
            onClick={() => onChange({ settings: { planMode: !planMode } })}
          />
          <div className="my-1 h-px bg-border/60" />
          {Object.values(PERMISSION_LEVELS).map((item) => (
            <MenuOption
              key={item.value}
              disabled={disabled}
              selected={level === item.value}
              label={item.label}
              hint={item.hint}
              onClick={() =>
                onChange({
                  settings: {
                    allowSave: item.allowSave,
                    allowLiveTest: item.allowLiveTest,
                    allowDelete: item.allowDelete,
                  },
                })
              }
            />
          ))}
        </>
      )}
    </MenuShell>
  );
}

/** ---- 思考与推理强度：跟随模型 + 关闭档 + 模型支持的档位，按模型能力呈现 ---- */

export function ThinkingMenu({
  settings,
  reasoning,
  disabled,
  onChange,
}: {
  settings: AgentSettings;
  /** 所选模型的思考能力；缺省（未选模型或后端未给出）时列出全部档位。 */
  reasoning?: AgentReasoningCapability;
  disabled?: boolean;
  onChange: (patch: { settings: Partial<AgentSettings> }) => void;
}) {
  const enabled = settings.thinkingEnabled === true;
  const effort = currentEffort(settings);

  return (
    <MenuShell
      icon={
        <Gauge
          className={cn(
            "h-3.5 w-3.5 shrink-0",
            enabled ? "text-amber" : "text-muted-foreground",
          )}
        />
      }
      label={thinkingLabel(settings)}
      title="思考开关与推理强度"
      panelLabel="思考与推理强度"
      panelClassName="w-[min(220px,86vw)]"
      disabled={disabled}
    >
      {(close) => (
        <>
          {thinkingOptions(reasoning).map((option) => (
            <MenuOption
              key={option.kind === "effort" ? option.effort : option.kind}
              disabled={disabled}
              selected={
                option.kind === "unset"
                  ? isThinkingUnset(settings.thinkingEnabled)
                  : option.kind === "off"
                    ? settings.thinkingEnabled === false
                    : enabled && effort === option.effort
              }
              label={
                option.kind === "unset"
                  ? THINKING_UNSET_LABEL
                  : option.kind === "off"
                    ? THINKING_OFF_LABEL
                    : THINKING_EFFORT_LABELS[option.effort]
              }
              onClick={() => {
                onChange({
                  settings:
                    option.kind === "unset"
                      ? { thinkingEnabled: null }
                      : option.kind === "off"
                        ? { thinkingEnabled: false }
                        : { thinkingEnabled: true, thinkingEffort: option.effort },
                });
                close();
              }}
            />
          ))}
        </>
      )}
    </MenuShell>
  );
}
