package event

const (
	quarter = 15 * 60 * 1000 // time zones differ by quarters of an hour
	zoneMin = -48            // -12:00
	zoneMax = 56             // +14:00
)

// Clock reads the time at the start of s, like "2026-12-28 21:50:12,123", if it is the moment ts in some time zone.
// n is its length without the digits after the milliseconds, 0 if there is no such time. zone counts quarters of an hour from -12:00.
// sep stands for the character between date and time (2: space, 3: T), frac is the one before the milliseconds (2: there are none).
func Clock(s string, ts int64) (n int, zone int64, sep, frac byte) {
	ms, sep, frac, n := clockAt(s)
	if n == 0 || (ms-ts)%quarter != 0 {
		return 0, 0, 0, 0
	}
	zone = (ms - ts) / quarter
	if zone < zoneMin || zone > zoneMax {
		return 0, 0, 0, 0
	}
	return n, zone - zoneMin, sep, frac
}

// clockAt reads "2026-12-28 21:50:12,123" at the start of s as if it were UTC. n is its length without
// the digits after the milliseconds, 0 if there is no such time.
func clockAt(s string) (ms int64, sep, frac byte, n int) {
	if len(s) < 19 || s[4] != '-' || s[7] != '-' || s[10] != ' ' && s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return 0, 0, 0, 0
	}
	num := func(from, to int) int64 {
		v := int64(0)
		for _, c := range []byte(s[from:to]) {
			if c < '0' || c > '9' {
				return -1 << 40
			}
			v = v*10 + int64(c-'0')
		}
		return v
	}
	y, mo, d, h, mi, sec := num(0, 4), num(5, 7), num(8, 10), num(11, 13), num(14, 16), num(17, 19)
	if y < 1980 || mo < 1 || mo > 12 || d < 1 || d > daysIn(y, mo) || h < 0 || h > 23 || mi < 0 || mi > 59 || sec < 0 || sec > 59 {
		return 0, 0, 0, 0
	}
	ms = ((daysTo(y, mo, d)*24+h)*60+mi)*60000 + sec*1000
	sep, n = 0x02, 19
	if s[10] == 'T' {
		sep = 0x03
	}
	frac = 0x02
	if len(s) >= 23 && (s[19] == ',' || s[19] == '.') {
		if m := num(20, 23); m >= 0 {
			return ms + m, sep, s[19], 23
		}
	}
	return ms, sep, frac, n
}

func daysIn(y, m int64) int64 {
	switch {
	case m == 2 && y%4 == 0 && (y%100 != 0 || y%400 == 0):
		return 29
	case m == 2:
		return 28
	case m == 4 || m == 6 || m == 9 || m == 11:
		return 30
	}
	return 31
}

// daysTo counts the days from 1970-01-01.
func daysTo(y, m, d int64) int64 {
	if m <= 2 {
		y--
		m += 12
	}
	return 365*y + y/4 - y/100 + y/400 + (153*(m-3)+2)/5 + d - 1 - 719468
}
