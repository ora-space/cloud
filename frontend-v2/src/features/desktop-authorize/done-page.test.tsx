import { render, screen, waitFor } from '@testing-library/react'
import { QueryClient } from '@tanstack/react-query'
import { createMemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import { App } from '@/app/app'
import { routes } from '@/app/routes'
import { demoUser, fakeBackend } from '@/test/backend'

const renderAt = (path: string) => {
  const router = createMemoryRouter(routes, { initialEntries: [path] })
  render(<App router={router} client={new QueryClient()} />)
}

const host = window.location.host

describe('desktop authorize result', () => {
  it('names the account when the browser still has its session', async () => {
    const seen = fakeBackend((c) => (c.url === '/api/v1/me' ? { status: 200, data: demoUser } : undefined))
    renderAt('/desktop/authorize/done?result=signed-in')
    expect(await screen.findByText(`desktop 已以「演示用户」的身份连上 ${host}`)).toBeInTheDocument()
    expect(screen.getByRole('heading')).toHaveTextContent('已登录 Ora desktop')
    expect(screen.getByText('回到 Ora 即可，可以关闭这个页面')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '打开 Ora' })).toHaveAttribute('href', 'ora://open')
    expect(seen).toEqual(['GET /api/v1/me'])
  })

  it('shows the sign-in without a name on 401 and never asks to sign in', async () => {
    const seen = fakeBackend((c) => (c.url === '/api/v1/me' ? { status: 401, data: {} } : undefined))
    renderAt('/desktop/authorize/done?result=signed-in')
    await waitFor(() => expect(seen).toEqual(['GET /api/v1/me']))
    expect(await screen.findByText(`desktop 已连上 ${host}`)).toBeInTheDocument()
    expect(screen.getByRole('heading')).toHaveTextContent('已登录 Ora desktop')
    expect(screen.getByRole('link', { name: '打开 Ora' })).toHaveAttribute('href', 'ora://open')
    expect(screen.queryByText('登录 Ora')).not.toBeInTheDocument()
    expect(seen).toEqual(['GET /api/v1/me'])
  })

  it('falls back to the nameless sentence when the display name is empty', async () => {
    fakeBackend((c) => (c.url === '/api/v1/me' ? { status: 200, data: { ...demoUser, displayName: '' } } : undefined))
    renderAt('/desktop/authorize/done?result=signed-in')
    expect(await screen.findByText(`desktop 已连上 ${host}`)).toBeInTheDocument()
    expect(screen.queryByText(/「」/)).not.toBeInTheDocument()
  })

  it('shows the sign-in without a name when the server cannot be reached', async () => {
    fakeBackend((c) => (c.url === '/api/v1/me' ? { status: 500, data: {} } : undefined))
    renderAt('/desktop/authorize/done?result=signed-in')
    expect(await screen.findByText(`desktop 已连上 ${host}`)).toBeInTheDocument()
  })

  it.each([
    ['cancelled', '已取消', 'desktop 没有登录'],
    ['failed', '没有完成', '请回到 Ora 重试'],
    ['', '没有完成', '请回到 Ora 重试'],
    ['bogus', '没有完成', '请回到 Ora 重试'],
  ])('shows result=%j without a request or an 打开 Ora link', async (result, title, body) => {
    const seen = fakeBackend(() => undefined)
    renderAt(result ? `/desktop/authorize/done?result=${result}` : '/desktop/authorize/done')
    expect(await screen.findByRole('heading')).toHaveTextContent(title)
    expect(screen.getByText(body)).toBeInTheDocument()
    expect(screen.getByText('回到 Ora 即可，可以关闭这个页面')).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: '打开 Ora' })).not.toBeInTheDocument()
    expect(seen).toEqual([])
  })
})
