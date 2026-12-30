package server

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/schedule"
)

// Request fields only. Responses and history retain their existing codecs.
type apiInstant struct{ *time.Time }

// An absent override keeps the calendar run time. An explicit year-one
// instant is a real override, even though time.Time.IsZero reports true.
func (v apiInstant) IsZero() bool { return v.Time == nil }

func (v *apiInstant) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// Jackson trims strings and treats an empty optional instant as absent.
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	if raw == "" {
		v.Time = nil
		return nil
	}
	parsed, err := schedule.ParseISOTime(raw, schedule.JacksonInstant)
	if err != nil {
		return err
	}
	v.Time = &parsed.Clock
	return nil
}
