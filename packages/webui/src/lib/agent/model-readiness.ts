import { request } from '../api'
/** 模型经绑定与协议模型策略解析后的思考能力；efforts 是面板可以提供的档位。 */
export interface AgentReasoningCapability {
  kind: string; disable: boolean; levels: string[]; defaultEffort?: string; defaultMode?: string; efforts: string[]
}
export interface AgentModelReadiness {
  sourceId: string; modelId: string; modelName: string; available: boolean
  modelTools: boolean; capabilitySource: string; bindingKind?: string; bindingTools: boolean
  protocolId?: string; revision?: string; canRepair: boolean; reasonCode?: string; reason?: string
  reasoning?: AgentReasoningCapability
}
export const agentModelAPI = {
  list: () => request<{ items: AgentModelReadiness[] }>('/agent/models').then((result) => result.items ?? []),
  verifyTools: (sourceId: string, modelId: string) => request<AgentModelReadiness>('/agent/models/verify-tools', { method: 'POST', body: { sourceId, modelId } }),
}
