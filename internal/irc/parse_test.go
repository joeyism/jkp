package irc

import (
	"reflect"
	"testing"
)

func TestParseLineExtractsIRCv3Tags(t *testing.T) {
	msg := parseLine("@account=g1a2b3c4;msgid=abc :g1a2b3c4!~u@host PRIVMSG host :hello world")
	if msg.tags["account"] != "g1a2b3c4" || msg.tags["msgid"] != "abc" {
		t.Fatalf("tags = %#v", msg.tags)
	}
	if msg.prefix != "g1a2b3c4!~u@host" || msg.command != "PRIVMSG" || !reflect.DeepEqual(msg.params, []string{"host"}) || msg.trailing != "hello world" {
		t.Fatalf("parsed message = %#v", msg)
	}
}

func TestParseLineHandlesValuelessAndEscapedTags(t *testing.T) {
	msg := parseLine("@draft/Tag;account=owner\\sadmin :srv 001 host :Welcome")
	if _, ok := msg.tags["draft/Tag"]; !ok || msg.tags["account"] != "owner admin" || msg.command != "001" {
		t.Fatalf("parsed message = %#v", msg)
	}
}

func TestNowUnixUsesNanosecondPrecisionForReplayCursor(t *testing.T) {
	if got := nowUnix(); got < 1_000_000_000_000_000 {
		t.Fatalf("nowUnix() = %d, want a nanosecond-scale timestamp", got)
	}
}
