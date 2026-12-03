package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// TodoTool lets the model keep a visible checklist for multi-step work. The list is in the tool
// call itself, which the client renders; the tool only validates it.
func TodoTool() *tools.Tool {
	return &tools.Tool{
		Name: "todo_write",
		Description: "Create and update a checklist for a task with three or more steps, so the user can follow progress and you do not lose track. " +
			"Send the COMPLETE list each time. Keep exactly one item in_progress while working; mark an item completed as soon as it is done, not in a batch at the end. " +
			"Skip it for trivial one-step requests.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"todos": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"content": map[string]any{"type": "string", "description": "What to do, imperative (\"Run the tests\")"},
							"status":  map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
						},
						"required": []string{"content", "status"},
					},
				},
			},
			"required": []string{"todos"},
		},
		CallFn: func(_ context.Context, p map[string]any) (any, error) {
			items, _ := p["todos"].([]any)
			if len(items) == 0 {
				return nil, errors.New("todos must not be empty")
			}
			var active, done int
			for _, it := range items {
				m, _ := it.(map[string]any)
				if strings.TrimSpace(fmt.Sprint(m["content"])) == "" {
					return nil, errors.New("every todo needs content")
				}
				switch m["status"] {
				case "in_progress":
					active++
				case "completed":
					done++
				case "pending":
				default:
					return nil, fmt.Errorf("invalid status %v", m["status"])
				}
			}
			if active > 1 {
				return nil, errors.New("only one todo can be in_progress at a time")
			}
			return fmt.Sprintf("Todos updated: %d of %d done.", done, len(items)), nil
		},
	}
}
