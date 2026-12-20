package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/source"
)

// Read an explicitly supplied, complete webchat fixture. A legacy user row
// alone is not evidence that someone typed it (some UIs render an approval
// as a user bubble). Only separately confirmed typed turn IDs are eligible.
// Keep the original line locator and never infer event time from updated_at_ms.
func history(r io.Reader, rel string, bound source.WebChatMeta, typed map[string]bool) ([]Event, error) {
	var events []Event
	in := bufio.NewReader(r)
	for n := 1; ; n++ {
		line, err := in.ReadBytes('\n')
		if err == io.EOF {
			if len(line) > 0 {
				return nil, source.ErrSessionIncomplete
			}
			return events, nil
		}
		if err != nil {
			return nil, err
		}
		var row struct {
			source.WebChatMeta
			TurnKey string `json:"turn_key"`
			Seq     int64  `json:"seq"`
			Role    string `json:"role"`
			Text    string `json:"text"`
		}
		if err = json.Unmarshal(line, &row); err != nil {
			return nil, err
		}
		if row.Provider != "gemini" || row.Provider != bound.Provider || row.AccountKey != bound.AccountKey || row.ConversationID != bound.ConversationID {
			return nil, errors.New("mixed webchat identity")
		}
		if row.Role != "assistant" && !(row.Role == "user" && typed[row.TurnKey]) {
			continue
		}
		if row.TurnKey == "" || strings.HasPrefix(row.TurnKey, row.Role+":seq-") {
			return nil, errors.New("missing stable turn identity")
		}
		e := Event{
			Account: row.AccountKey, Thread: row.ConversationID, ID: row.TurnKey,
			Version: 1, Order: row.Seq, Kind: row.Role, Text: row.Text, Origin: "web",
			Observed: row.UpdatedAtMs, Legacy: fmt.Sprintf("%s#L%d", source.JSONLAnchorPrefix(rel), n),
		}
		if err := e.validate(); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
}
