package logging

import "io"

// turnStateKey names the Codex sticky-routing token in headers, client metadata, and
// response metadata events.
const turnStateKey = "x-codex-turn-state"

const redactedLogValue = "[REDACTED]"

type turnStatePhase uint8

const (
	turnStateSearching  turnStatePhase = iota // looking for the key
	turnStateAfterKey                         // between the key and its colon
	turnStateAfterColon                       // between the colon and the value
	turnStateInValue                          // dropping the value
)

// turnStateRedactor hides Codex turn states in a request log. It works on the final
// log stream, so it covers header lines and JSON bodies from every source, and a value
// may be split across writes.
type turnStateRedactor struct {
	w         io.Writer
	phase     turnStatePhase
	matched   int
	jsonKey   bool // the key was closed by a quote, so the value is JSON
	quoted    bool // the value is a JSON string
	nested    bool // the JSON is itself escaped inside a string
	backslash bool // the previous byte was a backslash
}

func newTurnStateRedactor(w io.Writer) *turnStateRedactor {
	return &turnStateRedactor{w: w}
}

func (r *turnStateRedactor) Write(payload []byte) (int, error) {
	start := 0
	flush := func(end int) error {
		if end <= start {
			return nil
		}
		_, errWrite := r.w.Write(payload[start:end])
		return errWrite
	}
	for index, char := range payload {
		switch r.phase {
		case turnStateSearching:
			r.match(char)
		case turnStateAfterKey:
			switch char {
			case '"':
				r.jsonKey = true
			case ':':
				r.phase = turnStateAfterColon
			case ' ', '\t', '\\':
			default:
				r.search(char)
			}
		case turnStateAfterColon:
			switch {
			case char == ' ' || char == '\t':
				continue
			case char == '\n' || char == '\r':
				r.search(char)
				continue
			case r.jsonKey && char == '"':
				r.quoted, r.nested, r.backslash = true, r.backslash, false
				r.phase = turnStateInValue
				if errFlush := flush(index + 1); errFlush != nil {
					return 0, errFlush
				}
				start = index + 1
				if _, errWrite := io.WriteString(r.w, redactedLogValue); errWrite != nil {
					return 0, errWrite
				}
				continue
			case r.jsonKey && (char == '[' || char == '\\'):
				r.backslash = char == '\\'
				continue
			case r.jsonKey:
				// Not a string, so it holds no token.
				r.search(char)
				continue
			}
			r.phase = turnStateInValue
			if errFlush := flush(index); errFlush != nil {
				return 0, errFlush
			}
			start = index + 1
			if _, errWrite := io.WriteString(r.w, redactedLogValue); errWrite != nil {
				return 0, errWrite
			}
		case turnStateInValue:
			ended := char == '\n' || char == '\r'
			if r.quoted && !ended {
				switch {
				case r.backslash:
					r.backslash = false
				case char == '\\' && !r.nested:
					r.backslash = true
				default:
					ended = char == '"' || char == '\\'
				}
			}
			start = index + 1
			if ended {
				start = index
				r.search(char)
			}
		}
	}
	if errFlush := flush(len(payload)); errFlush != nil {
		return 0, errFlush
	}
	return len(payload), nil
}

// search returns to looking for the key, starting with char.
func (r *turnStateRedactor) search(char byte) {
	*r = turnStateRedactor{w: r.w}
	r.match(char)
}

func (r *turnStateRedactor) match(char byte) {
	if char >= 'A' && char <= 'Z' {
		char += 'a' - 'A'
	}
	for {
		if turnStateKey[r.matched] == char {
			r.matched++
			break
		}
		if r.matched == 0 {
			return
		}
		// "x-" is the only text that repeats inside the key.
		if r.matched == len("x-codex-") {
			r.matched = len("x-")
		} else if r.matched == len("x-codex") {
			r.matched = len("x")
		} else {
			r.matched = 0
		}
	}
	if r.matched == len(turnStateKey) {
		r.matched = 0
		r.phase = turnStateAfterKey
	}
}
