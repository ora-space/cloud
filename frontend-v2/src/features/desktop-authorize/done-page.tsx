import { useSearchParams } from 'react-router'
import { useGetApiV1Me } from '@/api/me/me'
import { OraMark } from '@/components/ora-mark'
import { buttonVariants } from '@/components/ui/button'

type Result = 'signed-in' | 'cancelled' | 'failed'

/** Anything but the two known outcomes reads as failed, so a missing or mangled link still says something true enough. */
function resultFrom(params: URLSearchParams): Result {
  const result = params.get('result')
  return result === 'signed-in' || result === 'cancelled' ? result : 'failed'
}

/**
 * `/desktop/authorize/done`: where Ora desktop's loopback sends the browser once its sign-in has
 * settled. It sits outside the session gate, so a visitor without a session still sees the result
 * and is never asked to sign in. `result` is a parameter anyone can forge, so it only picks the
 * wording: the page issues and writes nothing, and only after a sign-in reads `GET /api/v1/me` once
 * for the display name, going without it on 401 or any other failure.
 */
export default function DesktopAuthorizeDonePage() {
  const [params] = useSearchParams()
  const result = resultFrom(params)
  const signedIn = result === 'signed-in'
  const me = useGetApiV1Me({ query: { enabled: signedIn, retry: false, staleTime: Infinity, refetchOnWindowFocus: false, refetchOnReconnect: false } })
  const name = me.data?.displayName
  const host = window.location.host

  let title, body
  if (signedIn) {
    title = '已登录 Ora desktop'
    body = name ? `desktop 已以「${name}」的身份连上 ${host}` : `desktop 已连上 ${host}`
  } else if (result === 'cancelled') {
    title = '已取消'
    body = 'desktop 没有登录'
  } else {
    title = '没有完成'
    body = '请回到 Ora 重试'
  }

  return <div className="flex h-svh items-center justify-center bg-sidebar px-4">
    <div className="flex w-full max-w-sm flex-col gap-4 rounded-2xl border bg-card p-8 text-sm">
      <OraMark className="size-10" />
      <h1 className="text-xl font-semibold tracking-tight">{title}</h1>
      <p>{body}</p>
      <p className="text-muted-foreground">回到 Ora 即可，可以关闭这个页面</p>
      {/* Only raises the desktop window; carries nothing, and an unregistered protocol simply does nothing. */}
      {signedIn && <a href="ora://open" className={buttonVariants({ className: 'self-start' })}>打开 Ora</a>}
    </div>
  </div>
}
