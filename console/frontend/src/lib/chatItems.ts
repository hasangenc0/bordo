import type { Message, TurnUsage } from '../types'
import { ALWAYS_OPEN } from '../components/ToolCard'

export type Item =
  | { kind: 'message'; msg: Message }
  | { kind: 'tools'; id: string; msgs: Message[] }

/**
 * Lay the chat out for reading. A run of quiet tool calls (reads, searches, listings) collapses to
 * one line, so twenty of them do not bury the prompts and replies around them. A single call stays
 * as it is, and actions that change something (deploy, push, diff) always get their own card.
 */
export function groupItems(messages: Message[]): Item[] {
  const out: Item[] = []
  let run: Message[] = []
  const flush = () => {
    if (run.length === 1) out.push({ kind: 'message', msg: run[0] })
    else if (run.length > 1) out.push({ kind: 'tools', id: run[0].id, msgs: run })
    run = []
  }
  for (const m of messages) {
    const quiet = !!m.tool && !ALWAYS_OPEN.has(m.tool.name)
    if (quiet) run.push(m)
    else {
      flush()
      out.push({ kind: 'message', msg: m })
    }
  }
  flush()
  return out
}

/** 12400 -> "12.4k", 1200000 -> "1.2M". */
export function compact(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (n >= 10_000) return `${Math.round(n / 1000)}k`
  if (n >= 1000) return `${(n / 1000).toFixed(1).replace(/\.0$/, '')}k`
  return String(n)
}

export function usageSummary(u: TurnUsage): string {
  const parts = [`${compact(u.input_tokens + (u.cache_read_tokens ?? 0) + (u.cache_write_tokens ?? 0))} in`, `${compact(u.output_tokens)} out`]
  if (u.tool_calls > 0) parts.push(`${u.tool_calls} tool call${u.tool_calls === 1 ? '' : 's'}`)
  if (u.seconds >= 1) parts.push(u.seconds >= 90 ? `${Math.round(u.seconds / 60)} min` : `${Math.round(u.seconds)}s`)
  return parts.join(' · ')
}

export function usageDetail(u: TurnUsage): string {
  const rows = [
    `Input ${u.input_tokens.toLocaleString()} tokens`,
    u.cache_read_tokens ? `Cached input ${u.cache_read_tokens.toLocaleString()}` : '',
    u.cache_write_tokens ? `Cache writes ${u.cache_write_tokens.toLocaleString()}` : '',
    `Output ${u.output_tokens.toLocaleString()} tokens`,
    `${u.model_calls} model call${u.model_calls === 1 ? '' : 's'}`,
    u.context_tokens ? `Context now ${u.context_tokens.toLocaleString()} tokens` : '',
  ]
  return rows.filter(Boolean).join('\n')
}

/** "Working · 5m 22s · ↓ 33.1k tokens": how long the turn has run and how much it has written. */
export function liveLine(live: { startedAt: number; usage?: TurnUsage }, now: number): string {
  const secs = Math.max(0, Math.floor((now - live.startedAt) / 1000))
  const parts: string[] = []
  if (secs >= 3) parts.push(secs >= 60 ? `${Math.floor(secs / 60)}m ${secs % 60}s` : `${secs}s`)
  if (live.usage && live.usage.output_tokens > 0) parts.push(`↓ ${compact(live.usage.output_tokens)} tokens`)
  return parts.join(' · ')
}
