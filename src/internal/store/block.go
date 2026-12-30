package store

import (
	"encoding/binary"

	"logd/internal/event"
)

// Block collects events column by column in the "Native" format of ClickHouse, the fastest way in.
type Block struct {
	rows int
	cols [15][]byte
}

const (
	cID = iota
	cTS
	cRecv
	cPolicy
	cPart
	cStep
	cHost
	cHostname
	cApp
	cFacility
	cLevel
	cLogger
	cBody
	cHead
	cFault
	// the text is by far the largest column and has its own place
)

const levelType = "Enum8('TRACE' = 0, 'DEBUG' = 1, 'INFO' = 2, 'WARN' = 3, 'ERROR' = 4, 'FATAL' = 5)"

var columns = [15][2]string{
	{"id", "UInt64"}, {"ts", "DateTime64(3, 'UTC')"}, {"recv", "DateTime64(3, 'UTC')"},
	{"policy", "UInt16"}, {"part", "DateTime('UTC')"}, {"step", "UInt8"},
	{"host", "String"}, {"hostname", "String"}, {"app", "String"},
	{"facility", "UInt8"}, {"level", levelType}, {"logger", "String"}, {"body", "UInt16"}, {"head", "String"}, {"fault", "UInt64"},
}

// TextBlock is a Block with its text column.
type TextBlock struct {
	Block
	msg []byte
	tmp []byte
}

func str(d []byte, s string) []byte {
	return append(binary.AppendUvarint(d, uint64(len(s))), s...)
}

// Place says in which partition an event is stored.
type Place struct {
	Policy uint16
	Part   uint32 // unix seconds, start of the hour or day
	Step   uint8  // hours: 1 or 24
}

func (b *TextBlock) Add(e *event.Event, p Place) {
	c, le := &b.cols, binary.LittleEndian
	c[cID] = le.AppendUint64(c[cID], e.ID)
	c[cTS] = le.AppendUint64(c[cTS], uint64(e.TS))
	c[cRecv] = le.AppendUint64(c[cRecv], uint64(e.Recv))
	c[cPolicy] = le.AppendUint16(c[cPolicy], p.Policy)
	c[cPart] = le.AppendUint32(c[cPart], p.Part)
	c[cStep] = append(c[cStep], p.Step)
	c[cHost] = str(c[cHost], e.Host)
	c[cHostname] = str(c[cHostname], e.Hostname)
	c[cApp] = str(c[cApp], e.App)
	c[cFacility] = append(c[cFacility], e.Facility)
	c[cLevel] = append(c[cLevel], byte(e.Level))
	c[cLogger] = str(c[cLogger], e.Logger)
	c[cBody] = le.AppendUint16(c[cBody], e.Body)
	head, msg := e.Msg[:e.Head], e.Msg[e.Head:]
	if e.Head > 0 && head[0] == mark { // looks like our own mark, nobody writes that on purpose
		head, msg = "", e.Msg
	}
	b.tmp = packHead(b.tmp[:0], head, e.TS)
	c[cHead] = append(binary.AppendUvarint(c[cHead], uint64(len(b.tmp))), b.tmp...)
	c[cFault] = le.AppendUint64(c[cFault], e.Fault)
	b.msg = str(b.msg, msg)
	b.rows++
}

// Merge appends the rows of o.
func (b *TextBlock) Merge(o *TextBlock) {
	for i := range b.cols {
		b.cols[i] = append(b.cols[i], o.cols[i]...)
	}
	b.msg = append(b.msg, o.msg...)
	b.rows += o.rows
}

func (b *TextBlock) Reset() {
	for i := range b.cols {
		b.cols[i] = b.cols[i][:0]
	}
	b.msg = b.msg[:0]
	b.rows = 0
}

func (b *TextBlock) Rows() int { return b.rows }

func (b *TextBlock) Size() int {
	n := len(b.msg)
	for i := range b.cols {
		n += len(b.cols[i])
	}
	return n
}

// Native returns the block ready to be sent.
func (b *TextBlock) Native() []byte {
	o := make([]byte, 0, b.Size()+512)
	o = binary.AppendUvarint(o, uint64(len(columns)+1))
	o = binary.AppendUvarint(o, uint64(b.rows))
	for i, c := range columns {
		o = append(str(str(o, c[0]), c[1]), b.cols[i]...)
	}
	return append(str(str(o, "msg"), "String"), b.msg...)
}
