package webchat

import (
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/source"
)

// View is a single selected conversation, never a guess from a sidebar title.
type View struct {
	Thread, Prompt, Answer string
	Steps                  []string
	Running, Complete      bool
	Observed               int64
}

// The native UI has no dependable turn ID. Require the exact final web
// question, unique within this conversation. Never overwrite a web answer.
func (c *checkpoint) supplement(turns []source.ArchivedTurn, v View) bool {
	if len(turns) == 0 || strings.TrimSpace(v.Prompt) == "" {
		return false
	}
	last := turns[len(turns)-1]
	if !last.Submitted || last.LocalOnly || last.Role != "user" || strings.HasPrefix(last.TurnKey, "user:seq-") || strings.TrimSpace(last.Text) != v.Prompt {
		return false
	}
	for _, t := range turns[:len(turns)-1] {
		if t.Role == "user" && strings.TrimSpace(t.Text) == v.Prompt {
			return false
		}
	}
	task := digest(last.TurnKey)
	for _, s := range v.Steps {
		c.add(Event{ID: digest("step\x00" + task + "\x00" + s), Kind: "step", Origin: "native", Text: s, Task: task, Observed: v.Observed})
	}
	if !v.Running && v.Complete && v.Answer != "" {
		c.add(Event{ID: digest("reply\x00" + last.TurnKey), Kind: "assistant", Text: v.Answer, Origin: "native", Observed: v.Observed})
	}
	return true
}

// axNode contains only public display attributes from a read-only AX walk.
// Exclude the composer, inputs, expandable reasoning, links and buttons.
type axNode struct {
	role, id, value              string
	selected, expanded, editable bool
	children                     []axNode
}

func selectedThread(n axNode, selected bool, ids map[string]bool) {
	selected = selected || n.selected
	if id, ok := strings.CutPrefix(n.id, "sidebar.conversation.c_"); ok && selected && id != "" {
		ids[id] = true
	}
	for _, child := range n.children {
		selectedThread(child, selected, ids)
	}
}

func uniqueThread(root axNode) string {
	ids := map[string]bool{}
	selectedThread(root, false, ids)
	if len(ids) == 1 {
		for id := range ids {
			return id
		}
	}
	return ""
}

func readView(root axNode, now int64) *View {
	thread := uniqueThread(root)
	if thread == "" {
		return nil
	}
	v := &View{Thread: thread, Observed: now}
	var paragraphs []string
	var walk func(axNode)
	walk = func(n axNode) {
		if n.id == "stop_button" {
			v.Running = true
		}
		if n.editable || n.expanded || n.role == "AXList" || n.role == "AXToolbar" || n.role == "AXLink" {
			return
		}
		switch {
		case n.role == "AXHeading" || strings.HasPrefix(n.id, "userMessage.expandButton"):
			v.Prompt = strings.TrimSpace(n.value)
			paragraphs = nil
			v.Steps = nil
			v.Complete = false
			return
		case v.Prompt == "" || v.Complete:
		case strings.HasPrefix(n.id, "thumb-up-") || strings.HasPrefix(n.id, "thumb-down-"):
			v.Complete = true
		case n.role == "AXTextArea":
			if body := strings.TrimSpace(n.value); body != "" {
				paragraphs = append(paragraphs, body)
			}
			return
		case n.role == "AXStaticText":
			if step := strings.TrimSpace(n.value); step != "" {
				v.Steps = append(v.Steps, step)
			}
			return
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(root)
	if v.Prompt == "" {
		return nil
	}
	if v.Complete && !v.Running {
		v.Answer = strings.Join(paragraphs, "\n\n")
		v.Steps = nil
	} else if !v.Running {
		v.Steps = nil
	}
	return v
}
