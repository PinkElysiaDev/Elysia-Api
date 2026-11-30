// 详情抽屉的展示/导出辅助（正文美化、导出 payload 组装、错误分类标签）。
import type { UsageBody, UsageLogDetail } from '@/lib/types'
import { tryParseJSON } from '@/lib/utils'
import { extractAssetRefs } from './asset-refs'

export function prettyPrintBody(content: string): string {
  if (!content) return ''
  const parsed = tryParseJSON(content)
  if (typeof parsed !== 'string') {
    return JSON.stringify(parsed, null, 2)
  }
  if (content.includes('data:')) {
    const blocks: string[] = []
    for (const rawLine of content.split('\n')) {
      const line = rawLine.trim()
      if (!line.startsWith('data:')) continue
      const payload = line.slice('data:'.length).trim()
      if (!payload || payload === '[DONE]') {
        blocks.push(payload || '')
        continue
      }
      const ev = tryParseJSON(payload)
      blocks.push(typeof ev === 'string' ? ev : JSON.stringify(ev, null, 2))
    }
    if (blocks.length > 0) return blocks.join('\n\n')
  }
  return content
}

/** 把详情重组为带标签的导出结构：总览 + 四段链路（请求体尽量解析为对象）+ 原始记录。 */
export function buildExportPayload(detail: UsageLogDetail) {
  const seg = (b: UsageBody | undefined) => ({
    content: tryParseJSON(b?.content ?? ''),
    truncated: b?.truncated ?? false,
  })
  // 外置媒体引用清单：正文内是占位符，导出时列出可回查的文件路径。
  const assets = extractAssetRefs(
    [detail.incomingBody, detail.outgoingBody, detail.providerResponse, detail.downstreamResponse]
      .map((b) => b?.content ?? '')
      .join('\n'),
  )
  return {
    overview: {
      requestId: detail.requestId,
      api: detail.platform,
      requestedModelGroup: detail.requestedModelGroup,
      groupName: detail.groupName,
      modelName: detail.modelName,
      sourceId: detail.sourceId,
      ingressRevision: detail.ingressRevision,
      upstreamRevision: detail.upstreamRevision,
      requestExecution: detail.requestExecution,
      responseExecution: detail.responseExecution,
      cacheSynthesis: detail.cacheSynthesis,
      systemStructure: detail.systemStructure,
      conversion: {
        from: detail.sourceFormat || detail.inputFormat || '',
        to: detail.targetFormat || detail.platform || '',
        chain: detail.conversionChain ?? [],
      },
      stream: detail.stream,
      statusCode: detail.statusCode,
      upstreamHttpStatus: detail.upstreamHttpStatus,
      delivery: detail.delivery,
      transportFailure: detail.transportFailure,
      conversionIssues: detail.conversionIssues,
      error: detail.error ?? '',
      errorKind: detail.errorKind ?? '',
      retryCount: detail.retryCount,
      retryEvents: detail.retryEvents ?? [],
      firstByteMs: detail.firstByteMs,
      durationMs: detail.durationMs,
      usage: detail.usage,
      usageDetail: detail.usageDetail,
      protocolUsageJSON: detail.protocolUsageJSON,
      startedAt: detail.startedAt,
      endedAt: detail.endedAt,
    },
    chain: {
      downstreamRequest: seg(detail.incomingBody),
      backendForward: seg(detail.outgoingBody),
      upstreamResponse: seg(detail.providerResponse),
      downstreamResponse: seg(detail.downstreamResponse),
    },
    // 媒体文件可经 GET /api/admin/usage/assets/<requestId>/<file> 回查。
    assets: assets.map((a: { requestId: string; file: string }) => `${a.requestId}/${a.file}`),
    raw: detail,
  }
}

export function errorKindLabel(kind: string): string {
  switch (kind) {
    case 'limit_exceeded':
      return '资源限制'
    case 'invalid_input':
      return '请求无效'
    case 'unsupported_capability':
      return '协议能力不支持'
    case 'client_canceled':
      return '客户端取消'
    case 'request_canceled':
      return '请求取消（来源未明）'
    case 'server_shutdown':
      return '服务关闭'
    case 'downstream_transport':
      return '下游传输故障'
    case 'conversion':
      return '协议转换失败' // 历史值域,现归入 invalid_request
    case 'invalid_request':
      return '请求无效'
    case 'authentication':
      return '认证失败'
    case 'permission':
      return '无权访问'
    case 'model_not_found':
      return '模型不存在'
    case 'rate_limit':
      return '限流'
    case 'overloaded':
      return '上游过载'
    case 'upstream':
      return '上游失败'
    case 'server':
      return '服务内部错误'
    case 'invalid_definition':
      return '协议定义无效'
    case 'unsupported_native':
      return '原生保留不支持'
    case 'resource_scope_mismatch':
      return '资源范围不匹配'
    case 'invalid_association':
      return '调用关联无效'
    case 'invalid_mutation':
      return '原生变更无效'
    case 'verification_required':
      return '需要重新验证'
    case 'verification_mismatch':
      return '验证版本不匹配'
    case 'incomplete_coverage':
      return '能力覆盖不全'
    case 'upstream_contract_violation':
      return '上游契约不符'
    case 'conversion_normalized':
      return '转换已规范化'
    case 'conversion_degraded':
      return '转换降级'
    case 'conversion_rejected':
      return '转换拒绝'
    case 'continuation_unavailable':
      return '续传不可用'
    case 'task_operation_failed':
      return '任务操作失败'
    case 'task_submission_uncertain':
      return '任务提交结果未明'
    case 'operation_cancelled':
      return '操作已取消'
    case 'operation_timeout':
      return '操作超时'
    case 'upstream_idle_timeout':
      return '上游空闲超时'
    case 'preparation_overloaded':
      return '准备阶段过载'
    default:
      return kind
  }
}

/** 按已有诊断定位失败阶段，不从逻辑状态码猜测故障来自请求还是上游。 */
export function failureOriginLabel(detail: UsageLogDetail): string {
  const issue = detail.conversionIssues?.find((item) => item.severity === 'error')
  const direction = issue?.direction || issue?.stage
  switch (direction) {
    case 'decode_event':
      return '上游事件解码失败'
    case 'decode_response':
      return '上游响应解码失败'
    case 'decode_request':
    case 'encode_request':
      return '本地处理失败'
    default:
      if (detail.errorKind === 'request_canceled') return '请求取消（来源未明）'
      if (detail.statusCode === 499) {
        if (!detail.delivery) return '客户端取消'
        return detail.delivery.cause === 'downstream_disconnected' ? '下游连接断开' : '请求取消（来源未明）'
      }
      return '调用失败'
  }
}
