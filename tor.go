package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

var defaultTorCookieFiles = []string{
	"/run/tor/control.authcookie",
	"/var/run/tor/control.authcookie",
	"/var/lib/tor/control_auth_cookie",
}

func torQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func torReadReply(br *bufio.Reader) (int, string, error) {
	var last string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return 0, last, err
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) < 3 {
			return 0, line, fmt.Errorf("tor: bad reply %q", line)
		}
		code, err := strconv.Atoi(line[:3])
		if err != nil {
			return 0, line, fmt.Errorf("tor: bad reply %q", line)
		}
		last = line
		if len(line) >= 4 && line[3] == '-' {
			continue
		}
		return code, line, nil
	}
}

func torRotateOnce(control, authCmd string) error {
	conn, err := net.DialTimeout("tcp", control, 5*time.Second)
	if err != nil {
		return fmt.Errorf("connect %s: %w", control, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	if _, err := io.WriteString(conn, authCmd+"\r\n"); err != nil {
		return err
	}
	code, line, err := torReadReply(br)
	if err != nil {
		return err
	}
	if code != 250 {
		return fmt.Errorf("auth failed: %s", line)
	}
	if _, err := io.WriteString(conn, "SIGNAL NEWNYM\r\n"); err != nil {
		return err
	}
	code, line, err = torReadReply(br)
	if err != nil {
		return err
	}
	if code != 250 {
		return fmt.Errorf("NEWNYM failed: %s", line)
	}
	_, _ = io.WriteString(conn, "QUIT\r\n")
	return nil
}

// torNewNym asks the Tor control port for a new circuit (SIGNAL NEWNYM).
// It authenticates with the configured password, cookie file or the default
// cookie files. If none of those work it tries null authentication.
func torNewNym(control, password, cookieFile string) error {
	control = strings.TrimSpace(control)
	if control == "" {
		return errors.New("tor control address is empty")
	}
	type candidate struct {
		label string
		cmd   string
	}
	var cands []candidate
	seen := map[string]bool{}
	addCmd := func(label, cmd string) {
		if seen[cmd] {
			return
		}
		seen[cmd] = true
		cands = append(cands, candidate{label: label, cmd: cmd})
	}
	addCookie := func(path, label string) {
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			return
		}
		addCmd(label, "AUTHENTICATE "+hex.EncodeToString(data))
	}
	if strings.TrimSpace(password) != "" {
		addCmd("password", "AUTHENTICATE "+torQuote(password))
	}
	if strings.TrimSpace(cookieFile) != "" {
		addCookie(strings.TrimSpace(cookieFile), "cookie "+cookieFile)
	}
	for _, path := range defaultTorCookieFiles {
		addCookie(path, "cookie "+path)
	}
	addCmd("null", "AUTHENTICATE")

	var errs []string
	for _, c := range cands {
		if err := torRotateOnce(control, c.cmd); err == nil {
			return nil
		} else {
			errs = append(errs, c.label+": "+err.Error())
		}
	}
	return fmt.Errorf("Tor NEWNYM failed (%s)", strings.Join(errs, "; "))
}
