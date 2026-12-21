// Package verifylog judges the log file of one `pgbackrest verify` run.
//
// The pgbackrest binary exits 0 even when verify finds invalid files: the outcome is the
// "status: ok" or "status: error" block it logs at info level. A scheduled
// verify writes that log to a file (--log-level-file=info --verbose) and
// `argus pgbackrest-verify` turns it into an exit code.
package verifylog

import (
	"bufio"
	"bytes"
	"regexp"
	"strconv"
	"strings"
)

// MaxBytes bounds the log that is read; a verbose verify of a month of backups
// logs a few hundred lines.
const MaxBytes = 16 << 20

// Result reasons. OK is the only healthy one.
const (
	OK            = "ok"
	NoRun         = "no_run"         // no "verify command begin" in the log
	Incomplete    = "incomplete"     // the run never logged its end
	CommandFailed = "command_failed" // the run ended with an exception
	NoResult      = "no_result"      // no result block (verify ran without --verbose)
	Ambiguous     = "ambiguous"      // more than one result block in one run
	VerifyError   = "verify_error"   // pgBackRest reported invalid or missing files
	NoBackups     = "no_backups"     // nothing was verified
	Unreadable    = "unreadable"     // a line exceeded the scanner limit
)

// Report summarizes the newest run in a log. It holds counts and backup labels
// only; labels are validated against pgBackRest's label format.
type Report struct {
	Result         string   `json:"result"`
	Stanza         string   `json:"stanza,omitempty"`
	Backups        int      `json:"backups"`
	ValidBackups   int      `json:"validBackups"`
	InvalidBackups []string `json:"invalidBackups,omitempty"`
	WALChecked     int      `json:"walChecked"`
	WALValid       int      `json:"walValid"`
	InvalidFiles   int      `json:"invalidFiles"`
	Warnings       int      `json:"warnings"`
}

// Healthy reports whether the run verified at least one backup without errors.
func (r *Report) Healthy() bool { return r.Result == OK }

var (
	header = regexp.MustCompile(
		`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3} P\d+ +([A-Z]+): (.*)$`,
	)
	stanza  = regexp.MustCompile(`^stanza: ([A-Za-z0-9_.-]{1,64})$`)
	status  = regexp.MustCompile(`^status: (ok|error)$`)
	archive = regexp.MustCompile(
		`^archiveId: [0-9]+-[0-9]+, total WAL checked: ([0-9]{1,9}), total valid WAL: ([0-9]{1,9})$`,
	)
	backup = regexp.MustCompile(
		`^backup: ([0-9]{8}-[0-9]{6}F(?:_[0-9]{8}-[0-9]{6}[DI])?), status: ([a-z -]+), ` +
			`total files checked: ([0-9]{1,9}), total valid files: ([0-9]{1,9})$`,
	)
	files = regexp.MustCompile(
		`^missing: ([0-9]{1,9}), checksum invalid: ([0-9]{1,9}), size invalid: ([0-9]{1,9}), other: ([0-9]{1,9})$`,
	)
)

type entry struct {
	level, message string
	more           []string
}

// Parse judges the newest verify run in data.
func Parse(data []byte) Report {
	entries, ok := split(data)
	if !ok {
		return Report{Result: Unreadable}
	}
	begin := -1
	for i, e := range entries {
		if strings.HasPrefix(e.message, "verify command begin ") {
			begin = i
		}
	}
	if begin < 0 {
		return Report{Result: NoRun}
	}
	report, run := scan(entries[begin+1:])
	report.Result = run.verdict(report)
	return report
}

// run is what the entries after "verify command begin" say about the command.
type run struct {
	results       int
	ended, failed bool
	blockHealthy  bool
}

func scan(entries []entry) (Report, run) {
	var report Report
	var r run
	for _, e := range entries {
		switch {
		case e.level == "WARN" || e.level == "ERROR":
			report.Warnings++
		case strings.HasPrefix(e.message, "verify command end: completed successfully"):
			r.ended = true
		case strings.HasPrefix(e.message, "verify command end: "):
			r.ended, r.failed = true, true
		}
		if m := stanza.FindStringSubmatch(e.message); m != nil && e.level == "INFO" {
			r.results++
			report.Stanza = m[1]
			r.blockHealthy = readBlock(&report, e.more)
		}
	}
	return report, r
}

func (r run) verdict(report Report) string {
	switch {
	case r.failed:
		return CommandFailed
	case !r.ended:
		return Incomplete
	case r.results == 0:
		return NoResult
	case r.results > 1:
		return Ambiguous
	case !r.blockHealthy, report.InvalidFiles > 0, len(report.InvalidBackups) > 0,
		report.WALChecked != report.WALValid:
		return VerifyError
	case report.ValidBackups == 0:
		return NoBackups
	default:
		return OK
	}
}

// readBlock adds a result block to the report and reports whether its status
// line said ok and every line was recognized.
func readBlock(report *Report, lines []string) bool {
	if len(lines) == 0 || status.FindStringSubmatch(lines[0]) == nil {
		return false
	}
	healthy := lines[0] == "status: ok"
	for _, line := range lines[1:] {
		if !readLine(report, line) {
			healthy = false
		}
	}
	return healthy
}

func readLine(report *Report, line string) bool {
	if m := archive.FindStringSubmatch(line); m != nil {
		report.WALChecked += atoi(m[1])
		report.WALValid += atoi(m[2])
		return true
	}
	if m := backup.FindStringSubmatch(line); m != nil {
		report.Backups++
		switch {
		case m[2] == "valid" && m[3] == m[4]:
			report.ValidBackups++
		case m[2] == "in-progress":
		default:
			report.InvalidBackups = append(report.InvalidBackups, m[1])
		}
		return true
	}
	if m := files.FindStringSubmatch(line); m != nil {
		for _, n := range m[1:] {
			report.InvalidFiles += atoi(n)
		}
		return true
	}
	return line == "no archives or backups exist in the repo" ||
		line == "archiveId: none found" || line == "backup: none found"
}

// split groups log lines into entries; a line without a header continues the
// previous entry, as pgBackRest indents multi-line messages.
func split(data []byte) ([]entry, bool) {
	var entries []entry
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), MaxBytes)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if m := header.FindStringSubmatch(line); m != nil {
			entries = append(entries, entry{level: m[1], message: m[2]})
			continue
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" && len(entries) > 0 {
			last := &entries[len(entries)-1]
			last.more = append(last.more, trimmed)
		}
	}
	return entries, scanner.Err() == nil
}

func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}
