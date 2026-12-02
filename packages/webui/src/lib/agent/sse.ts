import { clearToken, getToken } from "../auth";
import type { AgentStreamEvent } from "./types";

/**
 * 通用 SSE 客户端：fetch POST + ReadableStream 解析 `event:`/`data:` 行。
 * EventSource 不支持 POST 与 Authorization 头，故手写流解析。
 * 服务端事件 data 为单行 JSON（后端保证），此处按多行 data 拼接兜底。
 */
export async function streamAgentEvents(
  url: string,
  body: unknown,
  onEvent: (event: AgentStreamEvent) => void,
  signal?: AbortSignal,
): Promise<void> {
  const token = getToken();
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  if (token) headers.Authorization = `Bearer ${token}`;

  const response = await fetch(url, {
    method: "POST",
    headers,
    body: JSON.stringify(body),
    signal,
  });
  if (response.status === 409) {
    const payload = await response.json().catch(() => null);
    const code = payload?.error?.code ?? "session_running";
    const message = payload?.error?.message ?? "会话已有轮次进行中";
    throw new AgentStreamError(code, message, 409);
  }
  if (response.status === 401) {
    // 与 request()（lib/api.ts）同一出口：会话失效清掉本地令牌，页面层订阅
    // 后踢回登录页，而不是只展示「请求失败（401）」。
    clearToken();
    throw new AgentStreamError("unauthorized", "认证已失效，请重新登录", 401);
  }
  if (!response.ok || !response.body) {
    const text = await response.text().catch(() => "");
    let message = `请求失败（${response.status}）`;
    try {
      const payload = JSON.parse(text);
      if (payload?.error?.message) message = payload.error.message;
    } catch {
      /* keep default */
    }
    throw new AgentStreamError("stream_failed", message, response.status);
  }

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  const dispatch = (block: string) => {
    let eventType = "";
    const dataLines: string[] = [];
    // SSE 规范：冒号后的单个空格可选（`data:{...}` 合法）；仅剥掉这一个空格。
    const fieldValue = (field: string) => (field.startsWith(" ") ? field.slice(1) : field);
    for (const line of block.split("\n")) {
      if (line.startsWith("event:")) eventType = fieldValue(line.slice(6)).trim();
      else if (line.startsWith("data:")) dataLines.push(fieldValue(line.slice(5)));
    }
    if (!eventType || dataLines.length === 0) return;
    try {
      const parsed = JSON.parse(dataLines.join("\n")) as AgentStreamEvent;
      parsed.type = eventType as AgentStreamEvent["type"];
      onEvent(parsed);
    } catch {
      /* 单事件解析失败容忍 */
    }
  };

  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    // 兼容 CRLF 行尾：统一成 \n（含跨 chunk 拆开的 \r\n，缓冲区先整段归一再找帧界）。
    buffer = buffer.replace(/\r\n/g, "\n");
    let separator = buffer.indexOf("\n\n");
    while (separator >= 0) {
      dispatch(buffer.slice(0, separator));
      buffer = buffer.slice(separator + 2);
      separator = buffer.indexOf("\n\n");
    }
  }
  if (buffer.trim()) dispatch(buffer);
}

class AgentStreamError extends Error {
  code: string;
  status: number;
  constructor(code: string, message: string, status: number) {
    super(message);
    this.code = code;
    this.status = status;
  }
}
