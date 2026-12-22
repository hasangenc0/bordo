package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/hasangenc0/bordo/agent/internal/schedule"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	schedTick = 15 * time.Second
	// maxScheduledRuns bounds how many scheduled runs go at once; a due task waits for the next tick.
	maxScheduledRuns = 2
)

type schedulerState struct {
	store *schedule.Store

	mu      sync.Mutex
	running map[string]bool // task id -> a run is in flight
}

// initSchedules opens the task list, registers the agent's schedule tools and starts the clock.
func (s *Server) initSchedules(ctx context.Context) {
	loc := time.Local
	if tz := os.Getenv("BORDO_TZ"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		} else {
			s.logger.Warn("BORDO_TZ is not a time zone; using the machine's", "tz", tz)
		}
	}
	store, err := schedule.Open(filepath.Join(s.home, "schedules.json"), loc)
	if err != nil {
		s.logger.Error("scheduled tasks unavailable", "error", err)
		return
	}
	s.sched = &schedulerState{store: store, running: map[string]bool{}}
	s.registerScheduleTools()
	go s.scheduleLoop(ctx)
}

func (s *Server) scheduleLoop(ctx context.Context) {
	t := time.NewTicker(schedTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for _, task := range s.sched.store.Due(now) {
				if _, err := s.startScheduled(task); err != nil {
					s.logger.Warn("scheduled run not started", "task", task.Name, "reason", err)
				}
			}
		}
	}
}

var errBusy = errors.New("the previous run of this task is still going")

// startScheduled begins one run of a task in a new chat, so the result is in the chat list like any
// conversation, and returns that chat's id. The run goes on in the background.
func (s *Server) startScheduled(task schedule.Task) (string, error) {
	st := s.sched
	st.mu.Lock()
	if st.running[task.ID] {
		st.mu.Unlock()
		st.store.Skipped(task.ID)
		return "", errBusy
	}
	if len(st.running) >= maxScheduledRuns {
		st.mu.Unlock()
		return "", fmt.Errorf("%d scheduled runs are already going", maxScheduledRuns)
	}
	st.running[task.ID] = true
	st.mu.Unlock()
	release := func() { st.mu.Lock(); delete(st.running, task.ID); st.mu.Unlock() }

	chatID := uuid.New().String()
	title := task.Name + " · " + time.Now().In(st.store.Location()).Format("Jan 2 15:04")
	bg := context.Background()
	if err := s.chats.CreateSession(bg, chatID, title); err != nil {
		release()
		return "", err
	}
	prompt := fmt.Sprintf("[Scheduled task %q. It runs on its own and nobody is watching: do not ask questions, finish the work and report the result.]\n\n%s", task.Name, task.Prompt)
	if err := s.chats.AppendMessage(bg, chatID, "user", prompt); err != nil {
		release()
		return "", err
	}
	r, ctx, ok := s.runs.begin(chatID)
	if !ok {
		release()
		return "", errors.New("chat already running")
	}
	r.scheduled, r.readOnly = task.Name, !task.Writes
	session := s.sessions.Create(chatID)
	session.AddMessage("user", prompt)
	history := s.history(ctx, chatID, session, prompt, nil)
	st.store.Started(task.ID, chatID, time.Now())
	s.logger.Info("scheduled run", "task", task.Name, "chat", chatID, "writes", task.Writes)

	go s.runTurn(ctx, r, chatID, chatID, session, history, prompt)
	go func() {
		<-r.done
		release()
		var runErr error
		if r.failed.Load() {
			runErr = errors.New("the run ended with a model error")
		}
		if st.store.Finished(task.ID, runErr) {
			s.notify("failed", task.Name+" switched off", fmt.Sprintf("It failed %d times in a row.", schedule.MaxFailures), chatID)
		}
	}()
	return chatID, nil
}

// ---- tools ----

func str(p map[string]any, k string) string { v, _ := p[k].(string); return strings.TrimSpace(v) }

func taskView(t schedule.Task) map[string]any {
	m := map[string]any{"id": t.ID, "name": t.Name, "schedule": t.Schedule, "enabled": t.Enabled, "can_make_changes": t.Writes, "runs": t.Runs}
	if !t.Next.IsZero() {
		m["next_run"] = t.Next.Format(time.RFC3339)
	}
	if !t.LastRun.IsZero() {
		m["last_run"], m["last_status"], m["last_chat_id"] = t.LastRun.Format(time.RFC3339), t.LastStatus, t.LastChat
	}
	if t.LastError != "" {
		m["last_error"] = t.LastError
	}
	return m
}

func (s *Server) registerScheduleTools() {
	st := s.sched.store
	id := map[string]any{"type": "string", "description": "Task id from schedule_list"}
	s.tools.Register(&tools.Tool{
		Name: "schedule_list",
		Description: "List the scheduled tasks: when each runs next, and how the last run went. " +
			"Each run happens in its own chat, which appears in the chat list.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		CallFn: func(context.Context, map[string]any) (any, error) {
			out := []map[string]any{}
			for _, t := range st.List() {
				out = append(out, taskView(t))
			}
			return map[string]any{"tasks": out, "time_zone": st.Location().String(), "now": time.Now().In(st.Location()).Format(time.RFC3339)}, nil
		},
	})
	s.tools.Register(&tools.Tool{
		Name: "schedule_create",
		Description: "Run a prompt on a schedule, unattended, and notify the user's phone with the result. " +
			"schedule is a 5-field cron expression in the agent's time zone (\"30 8 * * 1-5\" is 08:30 on weekdays), @hourly, @daily, @weekly, @monthly, or \"@every 30m\" (at least 5m). " +
			"Write the prompt so it makes sense with no one to ask: say what to check and what to report. " +
			"By default the task can only read (list, query, search); set writes=true only if the user asked for changes (actions that always ask, like deleting a project, still ask and notify the user). The user approves creating a schedule.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{
			"name":     map[string]any{"type": "string", "description": "Short title, shown in the chat list"},
			"prompt":   map[string]any{"type": "string", "description": "What the agent should do on each run"},
			"schedule": map[string]any{"type": "string", "description": "Cron expression, @daily-style shortcut or @every <duration>"},
			"writes":   map[string]any{"type": "boolean", "description": "Allow tools that change things (default false)"},
		}, "required": []string{"name", "prompt", "schedule"}},
		ApprovalSummary: func(p map[string]any) string {
			prompt := str(p, "prompt")
			if r := []rune(prompt); len(r) > 200 {
				prompt = string(r[:200]) + "…"
			}
			w := "read-only"
			if b, _ := p["writes"].(bool); b {
				w = "CAN MAKE CHANGES unattended"
			}
			return fmt.Sprintf("Schedule %q (%s, %s): %s", str(p, "name"), str(p, "schedule"), w, prompt)
		},
		CallFn: func(_ context.Context, p map[string]any) (any, error) {
			w, _ := p["writes"].(bool)
			t, err := st.Create(schedule.Input{Name: str(p, "name"), Prompt: str(p, "prompt"), Schedule: str(p, "schedule"), Writes: w})
			if err != nil {
				return nil, err
			}
			return taskView(*t), nil
		},
	})
	s.tools.Register(&tools.Tool{
		Name:        "schedule_set_enabled",
		Description: "Pause or resume a scheduled task.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{"id": id, "enabled": map[string]any{"type": "boolean"}},
			"required": []string{"id", "enabled"}},
		CallFn: func(_ context.Context, p map[string]any) (any, error) {
			on, _ := p["enabled"].(bool)
			t, err := st.Update(str(p, "id"), nil, nil, nil, &on, nil)
			if err != nil {
				return nil, err
			}
			return taskView(*t), nil
		},
	})
	s.tools.Register(&tools.Tool{
		Name:        "schedule_delete",
		Description: "Delete a scheduled task. The user approves.",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"id": id}, "required": []string{"id"}},
		ApprovalSummary: func(p map[string]any) string {
			if t, err := st.Get(str(p, "id")); err == nil {
				return fmt.Sprintf("Delete scheduled task %q (%s)", t.Name, t.Schedule)
			}
			return "Delete scheduled task " + str(p, "id")
		},
		CallFn: func(_ context.Context, p map[string]any) (any, error) {
			if err := st.Delete(str(p, "id")); err != nil {
				return nil, err
			}
			return map[string]string{"status": "deleted"}, nil
		},
	})
	s.tools.Register(&tools.Tool{
		Name:        "schedule_run_now",
		Description: "Run a scheduled task once, now, in addition to its schedule. Returns the chat the run happens in.",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"id": id}, "required": []string{"id"}},
		CallFn: func(_ context.Context, p map[string]any) (any, error) {
			t, err := st.Get(str(p, "id"))
			if err != nil {
				return nil, err
			}
			chat, err := s.startScheduled(*t)
			if err != nil {
				return nil, err
			}
			return map[string]string{"chat_id": chat}, nil
		},
	})
}

// ---- REST ----

type taskBody struct {
	Name     *string `json:"name"`
	Prompt   *string `json:"prompt"`
	Schedule *string `json:"schedule"`
	Enabled  *bool   `json:"enabled"`
	Writes   *bool   `json:"writes"`
}

func (s *Server) scheduleRoutes(r chi.Router) {
	if s.sched == nil {
		return
	}
	st := s.sched.store
	bad := func(w http.ResponseWriter, err error) {
		code := http.StatusBadRequest
		if errors.Is(err, schedule.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
	}
	r.Get("/schedules", func(w http.ResponseWriter, _ *http.Request) {
		list := st.List()
		for i := range list { // the prompt can be long; the list shows the rest
			list[i].Prompt = strings.TrimSpace(list[i].Prompt)
		}
		writeJSON(w, http.StatusOK, map[string]any{"schedules": list, "time_zone": st.Location().String()})
	})
	r.Post("/schedules", func(w http.ResponseWriter, req *http.Request) {
		var b taskBody
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&b) != nil || b.Name == nil || b.Prompt == nil || b.Schedule == nil {
			bad(w, errors.New("name, prompt and schedule are required"))
			return
		}
		t, err := st.Create(schedule.Input{Name: *b.Name, Prompt: *b.Prompt, Schedule: *b.Schedule, Writes: b.Writes != nil && *b.Writes})
		if err != nil {
			bad(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, t)
	})
	r.Put("/schedules/{id}", func(w http.ResponseWriter, req *http.Request) {
		var b taskBody
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&b) != nil {
			bad(w, errors.New("invalid body"))
			return
		}
		t, err := st.Update(chi.URLParam(req, "id"), b.Name, b.Prompt, b.Schedule, b.Enabled, b.Writes)
		if err != nil {
			bad(w, err)
			return
		}
		writeJSON(w, http.StatusOK, t)
	})
	r.Delete("/schedules/{id}", func(w http.ResponseWriter, req *http.Request) {
		if err := st.Delete(chi.URLParam(req, "id")); err != nil {
			bad(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	})
	r.Post("/schedules/{id}/run", func(w http.ResponseWriter, req *http.Request) {
		t, err := st.Get(chi.URLParam(req, "id"))
		if err != nil {
			bad(w, err)
			return
		}
		chat, err := s.startScheduled(*t)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, errBusy) {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"chat_id": chat})
	})
}
