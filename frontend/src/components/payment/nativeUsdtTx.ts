// EVM and Solana format checks follow the KISS deposit form. Solana preserves case.
const EVM_TX_HASH_RE = /^0x[0-9a-f]{64}$/i
const SOLANA_TX_SIG_RE = /^[1-9A-HJ-NP-Za-km-z]{80,96}$/
const TRON_TX_HASH_RE = /^(?:0x)?[0-9a-f]{64}$/i
const ZERO_EVM_HASH_RE = /^0x0{64}$/i
const ALL_SOLANA_ZERO_RE = /^1+$/

export function isValidNativeUsdtTxHash(network: string, raw: string): boolean {
  const value = raw.trim()
  if (network === 'solana') return SOLANA_TX_SIG_RE.test(value) && !ALL_SOLANA_ZERO_RE.test(value)
  if (network === 'tron') return TRON_TX_HASH_RE.test(value) && !/^0{64}$/.test(value.replace(/^0x/i, ''))
  return EVM_TX_HASH_RE.test(value) && !ZERO_EVM_HASH_RE.test(value)
}

export function normalizeNativeUsdtTxHash(network: string, raw: string): string {
  const value = raw.trim()
  if (network === 'solana') return value
  if (network === 'tron') return value.replace(/^0x/i, '').toLowerCase()
  return value.toLowerCase()
}

export function isNativeUsdtCredited(status: string | undefined): boolean {
  return status?.toUpperCase() === 'COMPLETED'
}
