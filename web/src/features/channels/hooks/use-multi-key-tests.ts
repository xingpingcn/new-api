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
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'

import { handleServerError } from '@/lib/handle-server-error'

import { testChannelKeys } from '../api'
import { channelsQueryKeys } from '../lib'
import { STREAM_INCOMPATIBLE_ENDPOINTS } from '../lib/channel-test-options'
import type {
  Channel,
  ChannelKeyTestParams,
  ChannelKeyTestResult,
} from '../types'

type KeyTestRun = {
  channelId: number
  params: ChannelKeyTestParams
  controller: AbortController
}

export function useMultiKeyTests(
  channel: Channel | null,
  open: boolean,
  refresh: () => Promise<void>
) {
  const queryClient = useQueryClient()
  const controller = useRef<AbortController | null>(null)
  const view = useRef({ channelId: channel?.id, open, refresh })
  const [activeRun, setActiveRun] = useState<AbortController | null>(null)
  const [model, setModel] = useState('')
  const [endpoint, setEndpoint] = useState('inherit')
  const [stream, setStream] = useState(false)
  const [results, setResults] = useState<Record<number, ChannelKeyTestResult>>(
    {}
  )
  const streamDisabled = STREAM_INCOMPATIBLE_ENDPOINTS.has(endpoint)
  useEffect(() => {
    view.current = { channelId: channel?.id, open, refresh }
  }, [channel?.id, open, refresh])

  const mutation = useMutation({
    mutationFn: async (run: KeyTestRun) => {
      if (run.controller.signal.aborted) return []
      const response = await testChannelKeys(
        run.channelId,
        run.params,
        run.controller.signal
      )
      return run.controller.signal.aborted ? [] : response
    },
    meta: { errorToast: false },
    onSuccess: (response, run) => {
      if (
        run.controller.signal.aborted ||
        controller.current !== run.controller
      ) {
        return
      }
      setResults((previous) => {
        const next = { ...previous }
        for (const result of response) next[result.key_index] = result
        return next
      })
    },
    onError: (error, run) => {
      if (
        !run.controller.signal.aborted &&
        controller.current === run.controller
      ) {
        handleServerError(error)
      }
    },
    onSettled: async (_data, _error, run) => {
      await queryClient.invalidateQueries({
        queryKey: channelsQueryKeys.lists(),
      })
      await queryClient.invalidateQueries({
        queryKey: channelsQueryKeys.pluginCredentials(run.channelId),
      })
      if (controller.current !== run.controller) return
      if (view.current.open && view.current.channelId === run.channelId) {
        await view.current.refresh()
      }
      if (controller.current === run.controller) setActiveRun(null)
    },
  })

  useEffect(() => {
    setResults({})
    setActiveRun(null)
    setModel('')
    setEndpoint('inherit')
    setStream(false)
    return () => {
      controller.current?.abort()
    }
  }, [channel?.id, open])

  return {
    model,
    setModel,
    endpoint,
    setEndpoint: (value: string | null) => {
      if (value === null) return
      setEndpoint(value)
      if (STREAM_INCOMPATIBLE_ENDPOINTS.has(value)) setStream(false)
    },
    stream: stream && !streamDisabled,
    setStream,
    streamDisabled,
    results,
    clearResults: () => setResults({}),
    isTesting: activeRun !== null,
    test: (keyIndex?: number) => {
      if (!channel || !open || activeRun !== null) return
      const active = new AbortController()
      controller.current = active
      setActiveRun(active)
      mutation.mutate({
        channelId: channel.id,
        controller: active,
        params: {
          model: model || undefined,
          endpoint_type: endpoint === 'auto' ? undefined : endpoint,
          stream: stream && !streamDisabled,
          ...(keyIndex === undefined ? {} : { key_index: keyIndex }),
        },
      })
    },
    cancel: () => {
      controller.current?.abort()
      setActiveRun(null)
    },
  }
}
