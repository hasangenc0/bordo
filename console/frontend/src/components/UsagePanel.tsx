import { useState } from 'react'
import { useFetch } from '../hooks/useFetch'
import { compact } from '../lib/chatItems'

interface Totals {
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  model_calls: number
  tool_calls: number
  turns: number
  seconds: number
}
interface UsageReport {
  period_days: number
  total: Totals
  days: Array<Totals & { date: string }>
  chats: Array<Totals & { id: string; title: string }>
}

const read = (t: Totals) => t.input_tokens + t.cache_read_tokens + t.cache_write_tokens
const all = (t: Totals) => read(t) + t.output_tokens

/** One bar per calendar day, so a quiet day is a gap and not a missing bar. */
function filled(r: UsageReport): Array<{ date: string; tokens: number }> {
  const byDay = new Map(r.days.map((d) => [d.date, all(d)]))
  const out: Array<{ date: string; tokens: number }> = []
  const today = new Date()
  for (let back = r.period_days - 1; back >= 0; back--) {
    const d = new Date(Date.UTC(today.getUTCFullYear(), today.getUTCMonth(), today.getUTCDate() - back))
    const key = d.toISOString().slice(0, 10)
    out.push({ date: key, tokens: byDay.get(key) ?? 0 })
  }
  return out
}

function Tile({ title, value, sub }: { title: string; value: string; sub?: string }) {
  return (
    <div className="stat-card">
      <div className="muted">{title}</div>
      <div className="usage-value">{value}</div>
      <div className="muted">{sub ?? '\u00a0'}</div>
    </div>
  )
}

/** Token usage over time, from the agent's own record of every reply. */
export function UsagePanel() {
  const [days, setDays] = useState(30)
  const usage = useFetch(async () => {
    const r = await fetch(`/api/usage?days=${days}`)
    if (!r.ok) throw new Error('The agent could not report usage')
    return (await r.json()) as UsageReport
  }, [days])
  const u = usage.data

  return (
    <>
      <div className="time-range-group">
        {[7, 30, 90].map((d) => (
          <button key={d} className={`time-range-btn${days === d ? ' time-range-btn--active' : ''}`} onClick={() => setDays(d)}>{d} days</button>
        ))}
      </div>
      {usage.error && <div className="notice notice--error">{usage.error}</div>}
      {u && u.total.turns === 0 && <div className="muted">No usage recorded in this period. Replies are counted from when this agent was updated.</div>}
      {u && u.total.turns > 0 && (
        <>
          <div className="usage-tiles">
            <Tile title="Read" value={compact(read(u.total))} sub={read(u.total) > 0 ? `${Math.round((u.total.cache_read_tokens / read(u.total)) * 100)}% from cache` : undefined} />
            <Tile title="Written" value={compact(u.total.output_tokens)} sub={`${u.total.model_calls} model calls`} />
            <Tile title="Replies" value={String(u.total.turns)} sub={`${compact(Math.round(all(u.total) / u.total.turns))} tokens each`} />
            <Tile title="Tool calls" value={String(u.total.tool_calls)} sub={`${Math.round(u.total.tool_calls / u.total.turns)} per reply`} />
          </div>
          <div className="stat-card">
            <div className="muted">Tokens per day</div>
            <div className="usage-bars" role="img" aria-label="Tokens per day">
              {(() => {
                const bars = filled(u)
                const top = Math.max(...bars.map((b) => b.tokens), 1)
                return bars.map((b) => (
                  <div key={b.date} className="usage-bar" title={`${b.date}: ${b.tokens.toLocaleString()} tokens`} style={{ height: `${Math.max((b.tokens / top) * 100, b.tokens > 0 ? 2 : 0)}%` }} />
                ))
              })()}
            </div>
          </div>
          {u.chats.length > 0 && (
            <div className="stat-card">
              <div className="muted">Most expensive chats</div>
              {u.chats.map((c) => (
                <div key={c.id} className="usage-chat">
                  <span className="usage-chat-title">{c.title || 'Untitled chat'}</span>
                  <span className="muted">{compact(all(c))} · {c.turns} {c.turns === 1 ? 'reply' : 'replies'}</span>
                </div>
              ))}
            </div>
          )}
        </>
      )}
    </>
  )
}
