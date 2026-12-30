package store

import (
	"strings"

	"logd/internal/event"
)

// A log line is stored in two columns: head (time, level, logger, thread) and msg (the text itself).
// The time in the head is the same as in the column ts, so it is replaced by a short mark. That saves a tenth of the disk.
//
// The mark is 5 bytes: 0x01, two bytes for the time zone, one for the character between date and time,
// one for the character before the milliseconds. None of them is a letter, so the word index does not see them.
// The column "line" of the tables puts the original line together again.

const mark = 0x01

// packHead appends the head of an event with the time ts in its short form.
func packHead(d []byte, head string, ts int64) []byte {
	n, zone, sep, frac := event.Clock(head, ts)
	if n == 0 {
		return append(d, head...)
	}
	d = append(d, mark, byte(0x02+zone>>4), byte(0x10+zone&15), sep, frac)
	return append(d, head[n:]...)
}

// lineSQL is the reverse of packHead as an expression for ClickHouse.
var lineSQL = func() string {
	at := func(i string) string { return "ascii(substring(head, " + i + ", 1))" }
	local := "addMinutes(ts, 15 * (16 * (" + at("2") + " - 2) + " + at("3") + " - 16 - 48))"
	return strings.Join(strings.Fields(`concat(if(ascii(head) = 1, concat(
		formatDateTime(`+local+`, '%Y-%m-%d'), if(`+at("4")+` = 2, ' ', 'T'), formatDateTime(`+local+`, '%H:%i:%S'),
		if(`+at("5")+` = 2, '', concat(substring(head, 5, 1), leftPad(toString(toUnixTimestamp64Milli(ts) % 1000), 3, '0'))),
		substring(head, 6)), head), msg)`), " ")
}()
