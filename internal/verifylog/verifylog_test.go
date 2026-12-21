package verifylog

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/ok.log")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestVerboseRunIsHealthy(t *testing.T) {
	r := Parse([]byte(fixture(t)))
	if !r.Healthy() || r.Stanza != "db" || r.Backups != 34 || r.ValidBackups != 34 ||
		r.WALChecked != 845 || r.WALValid != 845 || r.InvalidFiles != 0 || r.Warnings != 0 {
		t.Fatalf("report = %+v", r)
	}
}

// The block pgBackRest logs for a corrupt backup and a missing WAL segment.
const failed = `-------------------PROCESS START-------------------
2026-12-22 12:05:00.000 P00   INFO: verify command begin 2.59.3: --repo=1 --stanza=db --verbose
2026-12-22 12:05:09.000 P01   INFO: invalid checksum '20261220-045006F/bundle/1'
2026-12-22 12:05:10.000 P00   INFO: stanza: db
                                  status: error
                                    archiveId: 18-1, total WAL checked: 10, total valid WAL: 9
                                      missing: 1, checksum invalid: 0, size invalid: 0, other: 0
                                    backup: 20261213-045003F, status: valid, total files checked: 5, total valid files: 5
                                      missing: 0, checksum invalid: 0, size invalid: 0, other: 0
                                    backup: 20261220-045006F, status: invalid, total files checked: 5, total valid files: 4
                                      missing: 0, checksum invalid: 1, size invalid: 0, other: 0
2026-12-22 12:05:10.001 P00   INFO: verify command end: completed successfully (10000ms)
`

func TestErrorBlockFails(t *testing.T) {
	r := Parse([]byte(failed))
	if r.Result != VerifyError || r.InvalidFiles != 2 || r.ValidBackups != 1 ||
		!slices.Equal(
			r.InvalidBackups,
			[]string{"20261220-045006F"},
		) || r.WALChecked != 10 || r.WALValid != 9 {
		t.Fatalf("report = %+v", r)
	}
}

func TestOnlyTheNewestRunCounts(t *testing.T) {
	r := Parse([]byte(failed + fixture(t)))
	if !r.Healthy() || len(r.InvalidBackups) != 0 {
		t.Fatalf("newest run healthy, report = %+v", r)
	}
	r = Parse([]byte(fixture(t) + failed))
	if r.Result != VerifyError {
		t.Fatalf("newest run failed, report = %+v", r)
	}
}

func TestOkStatusWithInconsistentCountsFails(t *testing.T) {
	for name, edit := range map[string][2]string{
		"wal":         {"total valid WAL: 845", "total valid WAL: 844"},
		"backup":      {"total files checked: 1406, total valid files: 1406\n", "total files checked: 1406, total valid files: 1405\n"},
		"files":       {"missing: 0, checksum invalid: 0, size invalid: 0, other: 0\n", "missing: 0, checksum invalid: 0, size invalid: 0, other: 1\n"},
		"status":      {"status: valid, total files checked: 1404", "status: invalid, total files checked: 1404"},
		"unknown":     {"  status: ok\n", "  status: ok\n  something new\n"},
		"bad label":   {"backup: 20261207-170658F,", "backup: ../../x,"},
		"bad status":  {"status: ok\n", "status: maybe\n"},
		"big counter": {"total WAL checked: 845, total valid WAL: 845", "total WAL checked: 18446744073709551616845, total valid WAL: 18446744073709551616845"},
	} {
		t.Run(name, func(t *testing.T) {
			log := strings.Replace(fixture(t), edit[0], edit[1], 1)
			if log == fixture(t) {
				t.Fatalf("edit %q did not apply", edit[0])
			}
			if r := Parse([]byte(log)); r.Healthy() {
				t.Fatalf("report = %+v", r)
			}
		})
	}
}

func TestRunShape(t *testing.T) {
	ok := fixture(t)
	end := "2026-12-21 22:58:56.097 P00   INFO: verify command end: completed successfully (48567ms)\n"
	result := ok[strings.Index(ok, "2026-12-21 22:58:56.096"):strings.Index(ok, end)]
	for name, tc := range map[string]struct {
		log, want string
	}{
		"empty":      {"", NoRun},
		"no begin":   {strings.Replace(ok, "verify command begin", "info command begin", 1), NoRun},
		"incomplete": {strings.Replace(ok, end, "", 1), Incomplete},
		"exception": {
			strings.Replace(ok, end, "2026-12-21 22:58:56.097 P00   INFO: verify command end: aborted with exception [039]\n", 1),
			CommandFailed,
		},
		"not verbose": {strings.Replace(ok, result, "", 1), NoResult},
		"two results": {strings.Replace(ok, end, result+end, 1), Ambiguous},
		"empty repo": {
			"2026-12-21 22:58:07.535 P00   INFO: verify command begin 2.59.3: --stanza=db\n" +
				"2026-12-21 22:58:07.600 P00   INFO: stanza: db\n" +
				"                                    status: ok\n" +
				"                                      no archives or backups exist in the repo\n" + end,
			NoBackups,
		},
		"line too long": {ok + strings.Repeat("x", MaxBytes+1), Unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			if r := Parse([]byte(tc.log)); r.Result != tc.want {
				t.Fatalf("result = %+v, want %s", r, tc.want)
			}
		})
	}
}

func TestWarningsAreCountedNotFatal(t *testing.T) {
	log := strings.Replace(fixture(t), "2026-12-21 22:58:56.096 P00   INFO: stanza",
		"2026-12-21 22:58:30.000 P01   WARN: file missing '18-1/0000000100000000000000AA'\n"+
			"2026-12-21 22:58:56.096 P00   INFO: stanza", 1)
	if r := Parse([]byte(log)); !r.Healthy() || r.Warnings != 1 {
		t.Fatalf("report = %+v", r)
	}
}
