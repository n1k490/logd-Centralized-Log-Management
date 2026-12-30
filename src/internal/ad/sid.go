package ad

import (
	"encoding/binary"
	"strconv"
	"strings"
)

// sid writes a binary SID as S-1-5-21-...
func sid(b []byte) string {
	if len(b) < 8 || b[0] != 1 || len(b) != 8+4*int(b[1]) {
		return ""
	}
	n := uint64(0)
	for _, c := range b[2:8] {
		n = n<<8 | uint64(c)
	}
	s := "S-1-" + strconv.FormatUint(n, 10)
	for i := 8; i < len(b); i += 4 {
		s += "-" + strconv.FormatUint(uint64(binary.LittleEndian.Uint32(b[i:])), 10)
	}
	return s
}

func bytesOf(s string) []byte {
	p := strings.Split(s, "-")
	b := []byte{1, byte(len(p) - 3)}
	n, _ := strconv.ParseUint(p[2], 10, 48)
	for i := 5; i >= 0; i-- {
		b = append(b, byte(n>>(8*i)))
	}
	for _, x := range p[3:] {
		n, _ := strconv.ParseUint(x, 10, 32)
		b = binary.LittleEndian.AppendUint32(b, uint32(n))
	}
	return b
}
