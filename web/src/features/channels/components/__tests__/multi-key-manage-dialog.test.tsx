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
import {
  onlineManager,
  QueryClient,
  QueryClientProvider,
} from '@tanstack/react-query'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { useEffect, useState } from 'react'
import { afterEach, expect, test, vi } from 'vitest'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { channelsQueryKeys } from '../../lib'
import { channelSchema, type Channel, type KeyStatus } from '../../types'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { MultiKeyManageDialog } from '../dialogs/multi-key-manage-dialog'

afterEach(async () => {
  onlineManager.setOnline(true)
  vi.restoreAllMocks()
  useAuthStore.getState().auth.reset()
  await i18next.changeLanguage('en')
})

const multiKeyChannel = {
  id: 7,
  type: 61,
  key: '',
  name: 'Account Live',
  status: 1,
  created_time: 1,
  test_time: 0,
  response_time: 0,
  balance_updated_time: 0,
  channel_info: {
    is_multi_key: true,
    multi_key_size: 2,
    multi_key_polling_index: 0,
    multi_key_mode: 'random',
  },
}

function keyStatusResponse(keys: KeyStatus[]) {
  const enabled = keys.filter((key) => key.status === 1).length
  return {
    data: {
      success: true,
      data: {
        keys,
        total: keys.length,
        page: 1,
        page_size: 10,
        total_pages: 1,
        enabled_count: enabled,
        manual_disabled_count: 0,
        auto_disabled_count: keys.length - enabled,
      },
    },
  }
}

function OpenDialog(props: { channel: Channel }) {
  const { setCurrentRow } = useChannels()
  useEffect(() => {
    setCurrentRow(props.channel)
  }, [props.channel, setCurrentRow])
  return <MultiKeyManageDialog open onOpenChange={() => {}} />
}

test('translates the disabled reasons the server writes and shows upstream text as written', async () => {
  i18next.addResourceBundle('zhCN', 'translation', {
    'Plugin credential needs a new login': '插件凭证需要重新登录',
  })
  await i18next.changeLanguage('zhCN')
  const upstream = 'upstream said {{bad}}'
  vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: {
        keys: [
          {
            index: 0,
            status: 3,
            disabled_time: 1,
            reason: 'Plugin credential needs a new login',
          },
          { index: 1, status: 3, disabled_time: 1, reason: upstream },
        ],
        total: 2,
        page: 1,
        page_size: 10,
        total_pages: 1,
        enabled_count: 0,
        manual_disabled_count: 0,
        auto_disabled_count: 2,
      },
    },
  })
  const channel = channelSchema.parse(multiKeyChannel)

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  expect(await screen.findByText('插件凭证需要重新登录')).toBeInTheDocument()
  expect(screen.getByText(upstream)).toBeInTheDocument()
})

/** Opens Manage Keys from inside another dialog, as the channel drawer does. */
function ManageKeysInsideDialog(props: { channel: Channel }) {
  const { setCurrentRow } = useChannels()
  const [editOpen, setEditOpen] = useState(true)
  const [manageOpen, setManageOpen] = useState(false)
  useEffect(() => {
    setCurrentRow(props.channel)
  }, [props.channel, setCurrentRow])
  return (
    <Dialog open={editOpen} onOpenChange={setEditOpen} title='Edit Channel'>
      <Button onClick={() => setManageOpen(true)}>Manage Keys</Button>
      <MultiKeyManageDialog open={manageOpen} onOpenChange={setManageOpen} />
    </Dialog>
  )
}

test('after a key is deleted, Escape closes Manage Keys and not the dialog that opened it', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  const post = vi.spyOn(api, 'post')
  post
    .mockResolvedValueOnce(
      keyStatusResponse([
        { index: 0, status: 1 },
        { index: 1, status: 1 },
      ])
    )
    .mockResolvedValueOnce({ data: { success: true, message: '' } })
    .mockResolvedValueOnce(keyStatusResponse([{ index: 0, status: 1 }]))
  const queryClient = new QueryClient()
  const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
  const user = userEvent.setup()

  render(
    <QueryClientProvider client={queryClient}>
      <ChannelsProvider>
        <ManageKeysInsideDialog
          channel={channelSchema.parse(multiKeyChannel)}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(screen.getByRole('button', { name: 'Manage Keys' }))
  const manage = await screen.findByRole('dialog', {
    name: /Multi-Key Management/,
  })
  const row = await within(manage).findByRole('row', { name: /^#2\s/ })
  await user.click(within(row).getByRole('button', { name: 'Delete' }))
  await user.click(await screen.findByRole('button', { name: 'Continue' }))

  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  expect(within(manage).queryByText('#2')).not.toBeInTheDocument()
  expect(post).toHaveBeenNthCalledWith(
    2,
    '/api/channel/multi_key/manage',
    { channel_id: 7, action: 'delete_key', key_index: 1 },
    expect.anything()
  )
  // The credential panel in the edit drawer shows the lines that are left.
  expect(invalidate).toHaveBeenCalledWith({
    queryKey: channelsQueryKeys.pluginCredentials(7),
  })
  await waitFor(() =>
    expect(manage.contains(document.activeElement)).toBe(true)
  )

  await user.keyboard('{Escape}')
  await waitFor(() =>
    expect(
      screen.queryByRole('dialog', { name: /Multi-Key Management/ })
    ).not.toBeInTheDocument()
  )
  expect(screen.getByRole('dialog', { name: 'Edit Channel' })).toBeVisible()
})

test('a plugin channel shows each key its own balance', async () => {
  vi.spyOn(api, 'post').mockResolvedValue(
    keyStatusResponse([
      { index: 0, status: 1 },
      { index: 1, status: 1 },
      { index: 2, status: 1 },
    ])
  )
  const channel = channelSchema.parse({
    ...multiKeyChannel,
    channel_info: { ...multiKeyChannel.channel_info, multi_key_size: 3 },
    balance_detail: {
      amount: null,
      currency: 'USD',
      unlimited: false,
      windows: [],
      keys: {
        '0': { amount: 42, currency: 'CNY', unlimited: false, windows: [] },
        '1': {
          amount: null,
          currency: 'USD',
          unlimited: false,
          windows: [{ name: 'Daily', used: 30, limit: 40 }],
          error: 'Key rejected by upstream',
        },
      },
    },
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  const first = await screen.findByRole('row', { name: /^#1\s/ })
  expect(within(first).getByText('CN¥42')).toBeInTheDocument()
  const second = screen.getByRole('row', { name: /^#2\s/ })
  expect(within(second).getByText('75% used')).toBeInTheDocument()
  expect(within(second).getByText('Daily: 30 / 40')).toBeInTheDocument()
  expect(
    within(second).getByText('Last error: Key rejected by upstream')
  ).toBeInTheDocument()
  const balanceColumn = screen
    .getAllByRole('columnheader')
    .findIndex((header) => header.textContent === 'Balance')
  const third = screen.getByRole('row', { name: /^#3\s/ })
  expect(within(third).getAllByRole('cell')[balanceColumn]).toHaveTextContent(
    /^-$/
  )
})

test('tests the selected key or every key and shows individual failures without losing successful results', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  const post = vi.spyOn(api, 'post').mockImplementation(async (url, body) => {
    if (url === '/api/channel/multi_key/manage') {
      return keyStatusResponse([
        { index: 0, status: 1 },
        { index: 1, status: 3 },
      ])
    }
    const request = body as { key_index?: number }
    const results = [
      {
        key_index: 0,
        test_success: true,
        latency_ms: 42,
        old_status: 3,
        new_status: 1,
        action: 'auto_enabled',
      },
    ]
    if (request.key_index === undefined) {
      results.push({
        key_index: 1,
        test_success: false,
        latency_ms: 20,
        old_status: 3,
        new_status: 3,
        action: 'unchanged',
      })
    }
    return { data: { success: true, data: { results } } }
  })
  const queryClient = new QueryClient()
  const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={queryClient}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({
            ...multiKeyChannel,
            type: 1,
            models: 'gpt-4o-mini',
          })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  const first = await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(within(first).getByRole('button', { name: 'Test' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/channel/7/keys/test',
      expect.objectContaining({
        key_index: 0,
        stream: true,
        endpoint_type: 'inherit',
      }),
      expect.objectContaining({ signal: expect.any(AbortSignal) })
    )
  )
  expect(await screen.findByText('42 ms')).toBeVisible()
  expect(invalidate).toHaveBeenCalledWith({
    queryKey: channelsQueryKeys.lists(),
  })
  await user.click(screen.getByRole('button', { name: 'Test All Keys' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/channel/7/keys/test',
      expect.not.objectContaining({ key_index: expect.anything() }),
      expect.anything()
    )
  )
  expect(
    await within(screen.getByRole('row', { name: /^#2\s/ })).findByText(
      'Failed'
    )
  ).toBeVisible()
  expect(screen.getByText('42 ms')).toBeVisible()
})

test('cancels an in-progress key test and enables testing again without showing a failed probe', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  let probeSignal: AbortSignal | undefined
  vi.spyOn(api, 'post').mockImplementation(async (url, _body, config) => {
    if (url === '/api/channel/multi_key/manage') {
      return keyStatusResponse([{ index: 0, status: 1 }])
    }
    probeSignal = config?.signal as AbortSignal
    return new Promise((_resolve, reject) =>
      probeSignal?.addEventListener(
        'abort',
        () => reject(new DOMException('Aborted', 'AbortError')),
        { once: true }
      )
    )
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({ ...multiKeyChannel, type: 1 })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(screen.getByRole('button', { name: 'Test All Keys' }))
  expect(screen.getByRole('button', { name: 'Test' })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Cancel Test' }))
  await waitFor(() => expect(probeSignal?.aborted).toBe(true))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Test All Keys' })).toBeEnabled()
  )
  expect(screen.queryByText('Failed')).not.toBeInTheDocument()
})

test('sends the chosen model, protocol and stream option and disables stream for embeddings', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
    if (url === '/api/channel/multi_key/manage') {
      return keyStatusResponse([{ index: 0, status: 1 }])
    }
    return { data: { success: true, data: { results: [] } } }
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({
            ...multiKeyChannel,
            type: 1,
            models: 'gpt-4o-mini',
          })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(screen.getByRole('combobox', { name: 'Test Model' }))
  await user.click(await screen.findByRole('option', { name: 'gpt-4o-mini' }))
  await user.click(screen.getByRole('combobox', { name: 'Endpoint Type' }))
  await user.click(
    await screen.findByRole('option', {
      name: 'OpenAI Responses (/v1/responses)',
    })
  )
  const stream = screen.getByRole('switch', { name: 'Stream Mode' })
  expect(stream).toBeChecked()
  await user.click(stream)
  await user.click(screen.getByRole('button', { name: 'Test All Keys' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/channel/7/keys/test',
      { model: 'gpt-4o-mini', endpoint_type: 'openai-response', stream: false },
      expect.anything()
    )
  )
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Test All Keys' })).toBeEnabled()
  )
  await user.click(screen.getByRole('combobox', { name: 'Endpoint Type' }))
  await user.click(
    await screen.findByRole('option', { name: 'Embeddings (/v1/embeddings)' })
  )
  expect(screen.getByRole('switch', { name: 'Stream Mode' })).toHaveAttribute(
    'aria-disabled',
    'true'
  )
  expect(screen.getByRole('switch', { name: 'Stream Mode' })).not.toBeChecked()
})

test('a reader without channel operation permission cannot start a key test', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 2, username: 'reader', role: ROLE.ADMIN })
  vi.spyOn(api, 'post').mockResolvedValue(
    keyStatusResponse([{ index: 0, status: 1 }])
  )
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({ ...multiKeyChannel, type: 1 })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  const row = await screen.findByRole('row', { name: /^#1\s/ })
  expect(within(row).getByRole('button', { name: 'Test' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Test All Keys' })).toBeDisabled()
})

test('clears old probe results when deleting a key reindexes the remaining credentials', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  let deleted = false
  vi.spyOn(api, 'post').mockImplementation(async (url, body) => {
    if (url === '/api/channel/7/keys/test') {
      return {
        data: {
          success: true,
          data: {
            results: [
              {
                key_index: 0,
                test_success: true,
                latency_ms: 42,
                old_status: 1,
                new_status: 1,
                action: 'unchanged',
              },
            ],
          },
        },
      }
    }
    const request = body as { action: string }
    if (request.action === 'delete_key') {
      deleted = true
      return { data: { success: true } }
    }
    return keyStatusResponse(
      deleted
        ? [{ index: 0, status: 1 }]
        : [
            { index: 0, status: 1 },
            { index: 1, status: 1 },
          ]
    )
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({ ...multiKeyChannel, type: 1 })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  const first = await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(within(first).getByRole('button', { name: 'Test' }))
  expect(await screen.findByText('42 ms')).toBeVisible()
  const refreshed = await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(within(refreshed).getByRole('button', { name: 'Delete' }))
  await user.click(await screen.findByRole('button', { name: 'Continue' }))
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  expect(await screen.findByRole('row', { name: /^#1\s/ })).toBeVisible()
  expect(screen.queryByText('42 ms')).not.toBeInTheDocument()
})

test('canceling an offline queued probe prevents it from running after reconnecting', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
    if (url === '/api/channel/multi_key/manage') {
      return keyStatusResponse([{ index: 0, status: 1 }])
    }
    return { data: { success: true, data: { results: [] } } }
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({ ...multiKeyChannel, type: 1 })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await screen.findByRole('row', { name: /^#1\s/ })
  act(() => onlineManager.setOnline(false))
  await user.click(screen.getByRole('button', { name: 'Test All Keys' }))
  await user.click(screen.getByRole('button', { name: 'Cancel Test' }))
  act(() => onlineManager.setOnline(true))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Test All Keys' })).toBeEnabled()
  )
  expect(
    post.mock.calls.filter(([url]) => url === '/api/channel/7/keys/test')
  ).toHaveLength(0)
})

test('an empty status filter does not prevent testing keys elsewhere in the channel', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
  vi.spyOn(api, 'post').mockImplementation(async (_url, body) => {
    if ((body as { status?: number }).status !== 2) {
      return keyStatusResponse([{ index: 0, status: 1 }])
    }
    const response = keyStatusResponse([])
    response.data.data.enabled_count = 1
    return response
  })
  const user = userEvent.setup()
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channelSchema.parse({ ...multiKeyChannel, type: 1 })}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await screen.findByRole('row', { name: /^#1\s/ })
  await user.click(screen.getByText('All Status'))
  await user.click(
    await screen.findByRole('option', { name: 'Manual Disabled' })
  )
  expect(await screen.findByText('No keys found')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Test All Keys' })).toBeEnabled()
})
