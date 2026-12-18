import { useState } from 'react'
import { ChevronDown, ChevronRight, Check, X } from 'lucide-react'
import type { Message } from '../types'
import { ToolCard, title } from './ToolCard'

/** Several quiet tool calls as one line: "Used 12 tools", or what is running now. Click to see each. */
export function ToolGroup({ msgs }: { msgs: Message[] }) {
  const [open, setOpen] = useState(false)
  const tools = msgs.map((m) => m.tool!)
  const running = tools.filter((t) => t.status === 'running')
  const failed = tools.filter((t) => t.status === 'error').length
  const current = running[running.length - 1]
  const label = current ? `${title(current)} · ${tools.length - running.length}/${tools.length}` : `Used ${tools.length} tools`

  return (
    <div className={`tool-group${failed ? ' tool-group--failed' : ''}`}>
      <button type="button" className="tool-activity-head" onClick={() => setOpen((o) => !o)} aria-expanded={open}>
        {current ? <span className="spinner" aria-label="running" /> : (
          <span className="tool-activity-icon">{failed ? <X size={13} aria-label="some failed" /> : <Check size={13} aria-label="done" />}</span>
        )}
        <span className="tool-activity-title">{label}</span>
        {failed > 0 && <span className="tool-group-failed">{failed} failed</span>}
        <span className="tool-activity-caret">{open ? <ChevronDown size={14} aria-hidden="true" /> : <ChevronRight size={14} aria-hidden="true" />}</span>
      </button>
      {open && (
        <div className="tool-group-list">
          {msgs.map((m) => <ToolCard key={m.id} tool={m.tool!} />)}
        </div>
      )}
    </div>
  )
}
