const RELOAD_KEY = 'aitool.chunkReloadAt'
const RELOAD_COOLDOWN_MS = 15_000

const CHUNK_ERROR_PATTERNS = [
  'failed to fetch dynamically imported module',
  'importing a module script failed',
  'error loading dynamically imported module',
  'unable to preload css',
  'chunkloaderror',
  'loading chunk'
]

export function isChunkLoadError(error: unknown): boolean {
  if (!error) return false
  const message = typeof error === 'string'
    ? error
    : error instanceof Error
      ? `${error.name} ${error.message}`
      : typeof error === 'object' && 'message' in error
        ? String((error as { message?: unknown }).message ?? '')
        : String(error)
  const lower = message.toLowerCase()
  return CHUNK_ERROR_PATTERNS.some(pattern => lower.includes(pattern))
}

export function recoverFromChunkError(
  targetPath?: string,
  now = Date.now(),
  storage: Pick<Storage, 'getItem' | 'setItem'> | undefined = typeof sessionStorage !== 'undefined' ? sessionStorage : undefined,
  navigate: (url?: string) => void = (url) => {
    if (typeof window === 'undefined') return
    if (url && url.startsWith('/')) {
      window.location.assign(url)
      return
    }
    window.location.reload()
  }
): boolean {
  try {
    const raw = storage?.getItem(RELOAD_KEY)
    const last = raw ? Number(raw) : 0
    if (Number.isFinite(last) && last > 0 && now - last < RELOAD_COOLDOWN_MS) {
      return false
    }
    storage?.setItem(RELOAD_KEY, String(now))
  } catch {
    // sessionStorage 不可用时仍尝试单次恢复
  }
  navigate(targetPath)
  return true
}
