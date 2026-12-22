package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// wsPingEvery is how often an idle chat socket is pinged to keep proxies from closing it.
var wsPingEvery = 30 * time.Second

// handleChat serves one WebSocket client. The connection only carries frames: the work a message
// starts runs as a background run (see runs.go) that outlives the connection, so closing the UI
// or the mobile app does not interrupt it.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	sessionID := middleware.GetReqID(r.Context())
	chatID := r.URL.Query().Get("chat_id")
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("websocket upgrade failed", "error", err)
		return
	}
	defer conn.Close()
	// A message with pictures is large, but bounded: a bigger frame closes the socket (see images.go).
	conn.SetReadLimit(wsReadLimit)

	// One run per chat. Without a chat id nothing persists, so the run is tied to this connection.
	runKey := chatID
	if runKey == "" {
		runKey = "session:" + sessionID
	}

	session := s.sessions.Create(sessionID)
	s.logger.Info("chat session started", "session_id", sessionID, "chat_id", chatID)
	defer s.logger.Info("chat session ended", "session_id", sessionID)

	var writeMu sync.Mutex // gorilla/websocket allows one writer at a time
	write := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	sendFrame := func(f WSFrame) error {
		b, _ := json.Marshal(f)
		return write(b)
	}
	// A proxy in front of the agent (Cloudflare closes a socket that is idle for about 100 seconds)
	// must see traffic while a long turn is quiet. Pings are control frames: WriteControl may run
	// alongside the writer above, and the client's pong is handled by the read loop below.
	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		t := time.NewTicker(wsPingEvery)
		defer t.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-t.C:
				if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
					return
				}
			}
		}
	}()

	sub := &subscriber{send: write}
	defer s.runs.detachEverywhere(sub)
	if chatID == "" {
		defer s.runs.stop(runKey) // nobody can come back to this run
	}

	// A turn may be in flight from an earlier connection. Look before loading history so the
	// replay and the stored messages do not both show its final reply.
	active := s.runs.get(runKey)
	replay := active != nil && !active.isPersisted()

	if chatID != "" && s.chats != nil {
		msgs, _ := s.chats.GetMessages(r.Context(), chatID)
		if len(msgs) > 0 {
			_ = sendFrame(WSFrame{Type: "history", Messages: msgs})
			for _, m := range msgs {
				session.AddMessage(m.Role, m.Content)
			}
		}
	}
	if replay {
		_ = sendFrame(WSFrame{Type: "running"})
		active.attach(sub)
	}

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}

		var req ChatMessage
		if err := json.Unmarshal(msg, &req); err != nil {
			_ = sendFrame(WSFrame{Type: "error", Content: "invalid message format"})
			continue
		}

		if req.Type == "stop" {
			if !s.runs.stop(runKey) {
				_ = sendFrame(WSFrame{Type: "done"}) // nothing was running; just clear the client's busy state
			}
			continue
		}

		if req.ClientID != "" && s.accepted.has(req.ClientID) {
			_ = sendFrame(WSFrame{Type: "ack", ClientID: req.ClientID}) // a resend of a message we already have
			continue
		}

		// Pictures are checked before the message is accepted, so a refusal leaves nothing behind and
		// the app can resend without them.
		images, imgErr := decodeImages(req.Images)
		req.Images = nil // the encoded copy is not needed again
		if imgErr != nil {
			_ = sendFrame(WSFrame{Type: "error", ClientID: req.ClientID, Content: imgErr.Error()})
			continue
		}
		var imageRefs []chatstore.ImageRef
		if len(images) > 0 {
			s.refreshModelProvider()
			if p, _ := s.newProvider(""); p != nil && !supportsVision(p) {
				_ = sendFrame(WSFrame{Type: "error", ClientID: req.ClientID, Content: noVisionMessage})
				continue
			}
			if chatID != "" && s.chats != nil {
				var serr error
				if imageRefs, serr = s.saveImages(chatID, images); serr != nil {
					_ = sendFrame(WSFrame{Type: "error", ClientID: req.ClientID, Content: serr.Error()})
					continue
				}
			}
		}

		r2, ctx, ok := s.runs.begin(runKey)
		if !ok {
			_ = sendFrame(WSFrame{Type: "error", Content: "The agent is still working on the previous message in this chat. Wait for it, or press stop."})
			continue
		}

		if req.ClientID != "" {
			s.accepted.add(req.ClientID)
			_ = sendFrame(WSFrame{Type: "ack", ClientID: req.ClientID})
		}
		userContent := req.Content
		session.AddMessage("user", userContent)

		// Persist user message
		if chatID != "" && s.chats != nil {
			_ = s.chats.AppendMessageImages(r.Context(), chatID, "user", userContent, imageRefs)
			// Auto-title from first message
			existing, _ := s.chats.GetMessages(r.Context(), chatID)
			if len(existing) == 1 {
				title := userContent
				if title == "" {
					title = "Picture"
				}
				if len([]rune(title)) > 40 {
					title = string([]rune(title)[:40]) + "…"
				}
				_ = s.chats.UpdateTitle(r.Context(), chatID, title)
			}
		}

		if cmd, arg, ok := slashCommand(userContent); ok && cmd == "compact" {
			r2.attach(sub)
			go s.runCompact(ctx, r2, chatID, runKey, arg)
			continue
		}
		if cmd, _, ok := slashCommand(userContent); ok && cmd == "context" {
			r2.attach(sub)
			go s.runContext(ctx, r2, chatID, session)
			continue
		}

		// The stored history is authoritative: another connection may have run the previous turn,
		// and this connection's in-memory session would not have its reply.
		history := s.history(r.Context(), chatID, session, userContent, images)

		r2.attach(sub)
		go s.runTurn(ctx, r2, chatID, runKey, session, history, userContent)
	}
}

// history is the model transcript for a chat: the stored user messages and, for each assistant
// turn, the structured messages that produced the reply (tool calls and results included). Turns
// stored before transcripts existed fall back to their plain text. After a compaction the messages
// it covers are replaced by its summary.
func (s *Server) history(ctx context.Context, chatID string, session *Session, userContent string, images []harness.Image) []harness.Message {
	if chatID != "" && s.chats != nil {
		if turns, err := s.chats.GetTurns(ctx, chatID); err == nil {
			summary, content, covers := splitCompaction(turns)
			var out []harness.Message
			refs := map[int][]chatstore.ImageRef{}
			for _, t := range content[covers:] {
				if t.Role == "user" && len(t.Images) > 0 {
					refs[len(out)] = t.Images
				}
				out = append(out, turnMessages(t)...)
			}
			s.withHistoryImages(chatID, out, refs)
			if summary != "" {
				out = append([]harness.Message{harness.SummaryMessage(summary)}, out...)
			}
			return harness.Repair(out)
		}
	}
	return harness.Repair(append(session.Transcript(), harness.Message{Role: "user", Text: userContent, Images: images}))
}

// turnMessages is one stored message as the model's messages.
func turnMessages(t chatstore.Turn) []harness.Message {
	switch {
	case t.Role == "assistant" && t.TurnJSON != "":
		if m := harness.Unmarshal(t.TurnJSON); len(m) > 0 {
			return m
		}
		return []harness.Message{{Role: "assistant", Text: t.Content}}
	case t.Role == "user" || t.Role == "assistant":
		return []harness.Message{{Role: t.Role, Text: t.Content}}
	}
	return nil
}

// runTurn runs one agent turn to completion, independent of any connection. Everything the user
// should see goes through run.emit, which both streams it to attached clients and keeps it for
// clients that connect later.
func (s *Server) runTurn(ctx context.Context, r *run, chatID, runKey string, session *Session, history []harness.Message, userContent string) {
	defer s.runs.end(r)

	var fullReply string
	total := &r.usage // on the run, so a swarm's progress can be read while it works

	// persist stores the visible reply and the structured turn behind it.
	persist := func(reply string, turn []harness.Message) {
		if reply == "" && len(turn) == 0 {
			return
		}
		if reply == "" {
			reply = "(the agent worked but wrote no reply)"
		}
		r.mu.Lock()
		r.reply = reply
		r.mu.Unlock()
		session.AddMessage("assistant", reply)
		if len(history) > 0 { // history can be empty when the stored messages could not be read
			session.AppendTranscript(history[len(history)-1:], turn)
		} else {
			session.AppendTranscript(nil, turn)
		}
		if chatID != "" && s.chats != nil {
			pctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			usage := ""
			if u := total.snapshot(time.Since(r.started)); u != nil {
				if b, err := json.Marshal(u); err == nil {
					usage = string(b)
				}
			}
			_ = s.chats.AppendTurnUsage(pctx, chatID, reply, harness.Marshal(turn), usage)
		}
	}
	finish := func() {
		r.mu.Lock()
		r.persisted = true
		r.mu.Unlock()
		r.emit(WSFrame{Type: "done", Usage: total.snapshot(time.Since(r.started))})
	}

	// Pick up a key configured after startup (e.g. via 'bordo setup').
	s.refreshModelProvider()

	prov, why := s.newProvider("")
	if prov == nil {
		reply := fmt.Sprintf("%s; received: %q", strings.TrimSuffix(strings.TrimPrefix(why, "("), ")"), userContent)
		reply = "(" + reply + ")"
		r.emit(WSFrame{Type: "message", Role: "assistant", Content: reply})
		persist(reply, nil)
		finish()
		return
	}

	defer func() { total.log(s.logger, chatID, time.Since(r.started)) }()
	history = s.maybeAutoCompact(ctx, r, chatID, runKey, prov, session, history, userContent)
	events := harness.Events{
		Text: func(text string) {
			r.emit(WSFrame{Type: "message", Role: "assistant", Content: text})
			if fullReply != "" {
				fullReply += "\n\n" // keep text from separate model turns apart in saved history
			}
			fullReply += text
		},
		ToolCall: func(c harness.ToolCall) {
			total.addTool()
			r.emit(WSFrame{Type: "tool_call", ToolName: c.Name, Input: c.Input})
		},
		Usage: func(u harness.Usage) {
			total.add(u)
			r.emit(WSFrame{Type: "usage", Usage: total.snapshot(time.Since(r.started))})
			s.logger.Debug("model usage", "chat", chatID, "in", u.InputTokens, "out", u.OutputTokens, "cache_read", u.CacheReadTokens, "cache_write", u.CacheWriteTokens)
		},
		Compacted: func(note string) { s.logger.Info("context compacted", "chat", chatID, "note", note) },
		ModelWait: func(attempt int, waited time.Duration, err error) {
			if err != nil {
				s.logger.Warn("model call failed", "chat", chatID, "attempt", attempt, "after", waited.Round(time.Millisecond).String(), "error", err)
				return
			}
			s.logger.Warn("model call still waiting", "chat", chatID, "attempt", attempt, "waited", waited.String())
		},
	}
	ctx = withRun(harness.WithEvents(tools.ContextWithSession(ctx, workspaceID(chatID, runKey)), events), r)
	added, loopErr := s.buildAgent(r, prov, events).Run(ctx, history)

	switch {
	case ctx.Err() != nil:
		// Stopped by the user, cut short by a restart, or out of time. Say which, and keep the
		// work so far in the history so "continue" has something to continue from.
		r.mu.Lock()
		stopped, shutdown := r.stopped, r.shutdown
		r.mu.Unlock()
		note := "(stopped)"
		switch {
		case shutdown:
			note = "(interrupted: the agent restarted; say \"continue\" to pick this up again)"
		case !stopped:
			note = fmt.Sprintf("(this turn ran out of time after %s; say \"continue\" to carry on)", r.timeout)
		}
		r.emit(WSFrame{Type: "message", Role: "assistant", Content: note})
		if fullReply != "" {
			fullReply += "\n\n"
		}
		persist(fullReply+note, append(added, harness.Message{Role: "assistant", Text: note}))
	case loopErr != nil:
		s.logger.Error("agent loop error", "error", loopErr)
		r.emit(WSFrame{Type: "error", Content: modelErrorText(loopErr)})
		r.failed.Store(true)
		s.notifyFailed(r, chatID, loopErr)
		if fullReply != "" || len(added) > 0 {
			note := "(interrupted by a model error; the user may ask to continue)"
			if fullReply != "" {
				fullReply += "\n\n"
			}
			persist(fullReply+note, append(added, harness.Message{Role: "assistant", Text: note}))
		}
	default:
		persist(fullReply, added)
		s.notifyDone(r, chatID, fullReply)
	}
	finish()
}
