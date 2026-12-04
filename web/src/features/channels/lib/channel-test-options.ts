/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
// `path` is the client path an endpoint is tested on; a plugin channel offers
// only the endpoints its plugin's routes serve.
export const endpointTypeOptions: Array<{
  value: string
  label: string
  path?: string
}> = [
  { value: 'auto', label: 'NewAPI default' },
  {
    value: 'openai',
    label: 'OpenAI (/v1/chat/completions)',
    path: '/v1/chat/completions',
  },
  {
    value: 'openai-response',
    label: 'OpenAI Responses (/v1/responses)',
    path: '/v1/responses',
  },
  {
    value: 'openai-response-compact',
    label: 'OpenAI Response Compaction (/v1/responses/compact)',
    path: '/v1/responses/compact',
  },
  {
    value: 'anthropic',
    label: 'Anthropic (/v1/messages)',
    path: '/v1/messages',
  },
  {
    value: 'gemini',
    label: 'Gemini (/v1beta/models/{model}:generateContent)',
    path: '/v1beta/models/{model}:generateContent',
  },
  {
    value: 'jina-rerank',
    label: 'Jina Rerank (/v1/rerank)',
    path: '/v1/rerank',
  },
  {
    value: 'image-generation',
    label: 'Image Generation (/v1/images/generations)',
    path: '/v1/images/generations',
  },
  {
    value: 'embeddings',
    label: 'Embeddings (/v1/embeddings)',
    path: '/v1/embeddings',
  },
]

export const channelTestEndpointOptions = [
  { value: 'inherit', label: 'Follow global default' },
  ...endpointTypeOptions,
]

export const manualTestEndpointOptions = [
  { value: 'inherit', label: 'Follow test configuration' },
  ...endpointTypeOptions,
]

export function isTestEndpointType(value: string): boolean {
  return endpointTypeOptions.some((option) => option.value === value)
}

export function normalizeChannelTestEndpoint(value: unknown): string {
  if (typeof value !== 'string') return 'inherit'
  const endpoint = value.trim()
  return isTestEndpointType(endpoint) ? endpoint : 'inherit'
}

export const STREAM_INCOMPATIBLE_ENDPOINTS = new Set([
  'embeddings',
  'image-generation',
  'jina-rerank',
  'openai-response-compact',
])
