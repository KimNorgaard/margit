package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"unicode"
)

// sanitize drops control characters, so text from a server or an IdP can't
// send escape sequences to the terminal. Dropping ESC leaves the rest of a
// sequence as plain text.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// writeJSON writes v as one line of JSON. JSON escapes control characters,
// so it needs no sanitizing.
func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// writeFields writes name-value pairs, one per line, aligned.
func writeFields(w io.Writer, kv ...string) error {
	rows := make([][]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		rows = append(rows, []string{kv[i] + ":", sanitize(kv[i+1])})
	}
	return writeAligned(w, rows)
}

// writeTable writes a header and rows, aligned in columns.
func writeTable(w io.Writer, header []string, rows [][]string) error {
	lines := make([][]string, 0, len(rows)+1)
	lines = append(lines, header)
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, c := range row {
			cells[i] = sanitize(c)
		}
		lines = append(lines, cells)
	}
	return writeAligned(w, lines)
}

// writeAligned aligns rows in a buffer and writes it in one call, so a
// failed write to w is never lost inside the tabwriter.
func writeAligned(w io.Writer, rows [][]string) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		_, _ = fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	_ = tw.Flush()
	_, err := w.Write(buf.Bytes())
	return err
}
