// Preserve the original record for operators. Limit dashboard rendering to
// short, readable messages and never copy upstream bodies or headers to a tooltip.
export function codexQuotaMessage(input: unknown, t: (key: string) => string, status?: number): string {
  const text = typeof input === 'string' ? input.trim() : ''
  const raw = /[{}\r\n]|(?:headers?|authorization|cookie|api[-_]key|access_token|refresh_token)\s*["']?\s*[:=]|\bbearer\s|<html|<!doctype/i.test(text)
  if (status === 429 || /\b429\b|rate_limit_exceeded/.test(text)) return t('admin.accounts.usageWindow.quotaRateLimited')
  if (status === 403 || /\b403\b|permission_denied/i.test(text)) return t('admin.accounts.usageWindow.quotaForbidden')
  if (status === 503 || status === 529 || /overload|temporarily unavailable|server (?:is )?busy|at capacity|\b(?:503|529)\b|暂时繁忙|过载/i.test(text)) {
    return t('admin.accounts.usageWindow.quotaBusy')
  }
  if (raw && /token_(?:revoked|invalidated)|invalidated oauth token/i.test(text)) return t('admin.accounts.needsReauth')
  if (raw && (status === 401 || /\b401\b/.test(text))) return t('admin.accounts.usageWindow.quotaUnauthorized')
  if (raw || !text || text.length > 240) return t('admin.accounts.usageWindow.quotaReadFailed')
  return text
}
