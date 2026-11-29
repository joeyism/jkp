package irc

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// ircMessage is one parsed IRC line. Only the fields this product needs are
// extracted: prefix, command, middle params, and the trailing parameter.
type ircMessage struct {
	tags     map[string]string
	prefix   string
	command  string
	params   []string
	trailing string
}

// parseLine parses a single IRC protocol line. The format is:
//
//	[:prefix SPACE] command [params...] [":" trailing]
//
// Parsing is deliberately minimal. It covers the subset the real client
// consumes and nothing more.
func parseLine(line string) ircMessage {
	var msg ircMessage
	if strings.HasPrefix(line, "@") {
		if end := strings.IndexByte(line, ' '); end >= 0 {
			msg.tags = parseTags(line[1:end])
			line = line[end+1:]
		}
	}

	if strings.HasPrefix(line, ":") {
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			msg.prefix = line[1:]
			return msg
		}
		msg.prefix = line[1:sp]
		line = line[sp+1:]
	}

	// The trailing parameter is everything after the first " :".
	if idx := strings.Index(line, " :"); idx >= 0 {
		msg.trailing = line[idx+2:]
		line = line[:idx]
	}

	fields := strings.Fields(line)
	if len(fields) > 0 {
		msg.command = fields[0]
		msg.params = fields[1:]
	}
	return msg
}

func parseTags(raw string) map[string]string {
	tags := make(map[string]string)
	for _, item := range strings.Split(raw, ";") {
		key, value, hasValue := strings.Cut(item, "=")
		if key == "" {
			continue
		}
		if hasValue {
			tags[key] = unescapeTag(value)
		} else {
			tags[key] = ""
		}
	}
	return tags
}

func unescapeTag(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 == len(value) {
			out.WriteByte(value[i])
			continue
		}
		i++
		switch value[i] {
		case ':':
			out.WriteByte(';')
		case 's':
			out.WriteByte(' ')
		case '\\':
			out.WriteByte('\\')
		case 'r':
			out.WriteByte('\r')
		case 'n':
			out.WriteByte('\n')
		default:
			out.WriteByte(value[i])
		}
	}
	return out.String()
}

var (
	eventSeqMu sync.Mutex
	eventSeq   int
)

func newEventID() string {
	eventSeqMu.Lock()
	eventSeq++
	n := eventSeq
	eventSeqMu.Unlock()
	return "evt-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(n)
}

// nowUnix returns a nanosecond timestamp. The bridge uses this local arrival
// timestamp as a replay watermark; second precision can make distinct IRC
// messages received in the same second look like history.
func nowUnix() int64 { return time.Now().UnixNano() }
