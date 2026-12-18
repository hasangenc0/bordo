import { useEffect, useRef } from 'react'
import type { Message } from '../types'
import { Markdown } from './Markdown'
import { ToolCard } from './ToolCard'
import { ToolGroup } from './ToolGroup'
import { groupItems, usageDetail, usageSummary } from '../lib/chatItems'

interface Props {
  messages: Message[]
  busy: boolean
}

export function MessageList({ messages, busy }: Props) {
  const scrollRef = useRef<HTMLDivElement>(null)
  const stickRef = useRef(true)

  // Follow the conversation only while the user hasn't scrolled up to read.
  useEffect(() => {
    const el = scrollRef.current
    if (el && stickRef.current) el.scrollTop = el.scrollHeight
  }, [messages, busy])

  const lastIsTool = messages.length > 0 && !!messages[messages.length - 1].tool
  const lastTool = messages[messages.length - 1]?.tool
  const showThinking = busy && !(lastIsTool && lastTool?.status === 'running')

  return (
    <div
      className="message-list"
      ref={scrollRef}
      onScroll={(e) => {
        const el = e.currentTarget
        stickRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80
      }}
    >
      {groupItems(messages).map((item) =>
        item.kind === 'tools' ? (
          <div key={item.id} className="message message--tool">
            <ToolGroup msgs={item.msgs} />
          </div>
        ) : item.msg.tool ? (
          <div key={item.msg.id} className="message message--tool">
            <ToolCard tool={item.msg.tool} />
          </div>
        ) : (
          <div key={item.msg.id} className={`message message--${item.msg.role}`}>
            <div className={`message-bubble${item.msg.isError ? ' message-bubble--error' : ''}`}>
              {item.msg.role === 'assistant' ? <Markdown text={item.msg.content} /> : <p className="message-text">{item.msg.content}</p>}
              {item.msg.usage && <div className="message-usage" title={usageDetail(item.msg.usage)}>{usageSummary(item.msg.usage)}</div>}
            </div>
          </div>
        ),
      )}
      {showThinking && (
        <div className="message message--assistant">
          <div className="message-bubble thinking" aria-label="Bordo is thinking"><span /><span /><span /></div>
        </div>
      )}
    </div>
  )
}
