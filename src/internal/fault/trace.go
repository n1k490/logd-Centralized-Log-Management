package fault

import "strings"

// trace is what matters in a stack trace: the exception that caused everything, its message, and the place in the code.
type trace struct {
	class string // of the deepest cause
	text  string // its message
	outer uint64 // the exceptions around it
	place string // where in the program; the place in a library if the program does not appear
}

// readTrace goes through the lines after the first one.
func readTrace(s string) (t trace) {
	var own, top string // of the current exception
	python, skip := false, false
	next := func(head string) { // a new exception begins
		if t.class != "" {
			t.outer = (t.outer ^ hashOf(t.class)) * fnvPrime
		}
		if own != "" {
			t.place = own
		}
		own, top = "", ""
		t.class, t.text = head, ""
		if i := strings.Index(head, ": "); i >= 0 {
			t.class, t.text = head[:i], head[i+2:]
		}
		t.class = strings.TrimRight(t.class, ": \r")
	}
	for s != "" {
		var l string
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			l, s = s[:i], s[i+1:]
		} else {
			l, s = s, ""
		}
		b := strings.TrimLeft(l, " \t")
		if len(b) < 4 {
			continue
		}
		inside := len(b) < len(l)
		if skip = skip && inside; skip {
			continue
		}
		switch {
		case strings.HasPrefix(b, "at "):
			if own != "" {
				continue
			}
			f := frame(b[3:])
			if f == "" {
				continue
			}
			if top == "" {
				top = f
			}
			if !library(f) {
				own = f
			}
		case strings.HasPrefix(b, "Caused by: "):
			next(b[11:])
		case strings.HasPrefix(b, "Suppressed: "):
			skip = true
		case strings.HasPrefix(b, "File \""): // Python writes the deepest call last
			if f := pythonFrame(b); f != "" {
				own, python = f, true
			}
		case b[0] == '#' && digit(b[1]): // PHP: #0 /var/www/x.php(12): name()
			if i := strings.Index(b, "): "); i > 0 && own == "" {
				own = strings.TrimSuffix(cut(b[i+3:], "("), "\r")
			}
		case (t.class == "" || python) && !inside && exception(b, python):
			f := own
			next(b)
			own, python = f, false
		}
	}
	if own != "" {
		t.place = own
	}
	if t.place == "" {
		t.place = top
	}
	return t
}

func cut(s, at string) string {
	if i := strings.Index(s, at); i >= 0 {
		return s[:i]
	}
	return s
}

// exception tells whether a line starts with the name of an exception.
func exception(s string, any bool) bool {
	n := cut(s, ":")
	if len(n) == len(s) {
		n = strings.TrimRight(n, " \r")
	}
	if n == "" || len(n) > 200 || n[len(n)-1] == '.' {
		return false
	}
	dot := false
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(letter(c) || digit(c) || c == '.' || c == '_' || c == '$') {
			return false
		}
		dot = dot || c == '.'
	}
	return (dot || any) && (strings.HasSuffix(n, "Exception") || strings.HasSuffix(n, "Error") || strings.HasSuffix(n, "Throwable") || any && capital(n[strings.LastIndexByte(n, '.')+1]))
}

// frame writes "deployment.pay.war//ge.app.Pay$$Lambda$14/0x7f.call(Pay.java:55)" as ge.app.Pay.call
func frame(s string) string {
	s = strings.TrimSpace(cut(s, "("))
	s = strings.TrimPrefix(s, "async ")
	if i := strings.Index(s, "$$"); i > 0 { // made by Spring or for a lambda
		if j := strings.IndexByte(s[i:], '.'); j > 0 {
			s = s[:i] + s[i+j:]
		} else {
			s = s[:i]
		}
	}
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.Index(s, ".lambda$"); i > 0 { // lambda$main$0
		s = s[:i+1] + cut(s[i+8:], "$")
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func pythonFrame(s string) string {
	name := cut(s[6:], `"`)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.Index(s, ", in "); i > 0 {
		return name + " " + strings.TrimSpace(s[i+5:])
	}
	return name
}

var libraries = strings.Fields(`java. javax. jakarta. jdk. sun. com.sun. com.oracle. oracle. org.springframework. org.hibernate. org.apache. org.jboss. org.wildfly. org.eclipse. org.postgresql. com.mysql. org.mariadb.
	com.microsoft. com.zaxxer. com.fasterxml. com.google. com.ibm. weblogic. io.undertow. io.netty. io.vertx. io.smallrye. io.quarkus. io.micrometer. io.lettuce. redis.clients. reactor. rx. kotlin. kotlinx. scala. akka. groovy.
	org.codehaus. org.glassfish. org.omnifaces. org.primefaces. org.infinispan. org.quartz. org.junit. org.slf4j. ch.qos. net.sf. feign. okhttp3. retrofit2. com.netflix. com.rabbitmq. com.mongodb. org.mongodb. org.elasticsearch.
	org.keycloak. org.thymeleaf. liquibase. org.flywaydb. System. Microsoft. node: internal/ process.processTicks Module._ Object.Module. Function.Module. GeneratedMethodAccessor $Proxy`)

// library tells whether a place belongs to a library, so that it says little about the program.
func library(f string) bool {
	if i := strings.IndexByte(f, '.'); i < 0 {
		return false
	}
	for _, l := range libraries {
		if l[0] == f[0] && strings.HasPrefix(f, l) {
			return true
		}
	}
	return false
}

// steady is the hash of a place without the numbers that a compiler puts into names.
func steady(f string) uint64 {
	h := uint64(fnvStart)
	for i := 0; i < len(f); i++ {
		if !digit(f[i]) {
			h = (h ^ uint64(f[i])) * fnvPrime
		}
	}
	return h
}
