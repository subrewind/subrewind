// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// resetEnvSubrewind clears every SUBREWIND_* variable and points the data dir at a temp dir,
// so a real SUBREWIND_DATA_DIR on the dev machine is never touched; t.Setenv restores the
// environment afterwards. Returns the temp dir.
func resetEnvSubrewind(t *testing.T) string {
	t.Helper()
	for _, k := range []string{
		"SUBREWIND_ADDR", "SUBREWIND_DATA_DIR", "SUBREWIND_LOG_LEVEL", "SUBREWIND_LOG_FILE",
		"SUBREWIND_COOKIE_SECURE", "SUBREWIND_LANGUAGESERVICE_PYTHON",
		"SUBREWIND_TOKEN_TTL", "SUBREWIND_TOKEN_RENEW_AFTER", "SUBREWIND_TRUSTED_PROXIES",
	} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("SUBREWIND_DATA_DIR", dir)
	return dir
}

// testIdentityService builds a fully functional IdentityService — seeding and login both
// issue tokens. clock and issuer must be non-nil: IdentityService does not guard nil deps.
func testIdentityService(db *sql.DB) *application.IdentityService {
	return application.NewIdentityService(infsq.NewUserRepository(db), infauth.NewArgon2Hasher(),
		infauth.NewJWTIssuer([]byte("reset-cmd-test-secret-key-32b")), domain.RealClock(), identity.TokenPolicy{})
}

// seedUser creates an account in dir through the application layer, not by writing rows.
func seedUser(t *testing.T, dir, username, password string) {
	t.Helper()
	db, err := infsq.Open(filepath.Join(dir, "subrewind.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := testIdentityService(db).Bootstrap(t.Context(), username, password); err != nil {
		t.Fatal(err)
	}
}

// loginOK reports whether the given password logs in.
func loginOK(t *testing.T, dir, username, password string) bool {
	t.Helper()
	db, err := infsq.Open(filepath.Join(dir, "subrewind.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	_, _, err = testIdentityService(db).IssueToken(t.Context(), username, password)
	return err == nil
}

func run(t *testing.T, args []string, input string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	err = runResetPassword(args, strings.NewReader(input), &out, &errb)
	return out.String(), errb.String(), err
}

func TestResetPasswordCommandFromPipe(t *testing.T) {
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")

	out, _, err := run(t, []string{"ch"}, "brand-new-pw\n")
	if err != nil {
		t.Fatalf("reset-password: %v", err)
	}
	if !strings.Contains(out, "password reset") {
		t.Errorf("stdout should carry the result line, got %q", out)
	}
	if loginOK(t, dir, "ch", "password123") {
		t.Error("old password must no longer log in")
	}
	if !loginOK(t, dir, "ch", "brand-new-pw") {
		t.Error("new password should log in")
	}
}

func TestResetPasswordCommandKeepsEverythingElse(t *testing.T) {
	// The reason reset-password exists: nothing but the password changes.
	// (Deleting the users row with foreign keys on would cascade the whole database.)
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")
	dbPath := filepath.Join(dir, "subrewind.db")

	db, err := infsq.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Data owned by that user; it must survive the reset.
	if _, err := db.Exec(`INSERT INTO user_settings (owner_id, key, value, updated_at)
	                      VALUES (1, 'tts.url', 'http://kokoro:8000', '2026-12-13T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if _, _, err := run(t, []string{"ch"}, "brand-new-pw\n"); err != nil {
		t.Fatalf("reset-password: %v", err)
	}

	db, err = infsq.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM user_settings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("other user data must be untouched, user_settings rows = %d, want 1", n)
	}
	if err := db.QueryRow(`SELECT count(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("user count should still be 1, got %d", n)
	}
}

func TestResetPasswordCommandStdoutOnlyHasResult(t *testing.T) {
	// In pipe mode stdout carries only the result line (prompts go to stderr), so a
	// redirect stays clean.
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")

	out, errOut, err := run(t, []string{"ch"}, "brand-new-pw\n")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimRight(out, "\n"), "\n"); lines != 0 {
		t.Errorf("stdout should be one line, got %d: %q", lines+1, out)
	}
	if !strings.Contains(errOut, "new password") {
		t.Errorf("prompt belongs on stderr, got %q", errOut)
	}
}

func TestResetPasswordCommandRejectsBadInput(t *testing.T) {
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")

	cases := []struct {
		name  string
		args  []string
		input string
		want  string // substring the error must contain
	}{
		{"no username", nil, "", "usage"},
		{"empty username", []string{""}, "", "usage"},
		{"too many args", []string{"a", "b"}, "", "usage"},
		{"empty stdin", []string{"ch"}, "", "read password"},
		{"empty line", []string{"ch"}, "\n", "must not be empty"},
		{"password too short", []string{"ch"}, "short\n", "8-256"},
		{"unknown user", []string{"nobody"}, "brand-new-pw\n", "no account named"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := run(t, c.args, c.input)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error should contain %q, got %q", c.want, err.Error())
			}
		})
	}
	// None of these failures may touch the original password.
	if !loginOK(t, dir, "ch", "password123") {
		t.Error("after every failure path the original password must still log in")
	}
}

func TestResetPasswordCommandKeepsTrailingSpacesInPassword(t *testing.T) {
	// Spaces belong to the password: only the line ending is stripped.
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")

	if _, _, err := run(t, []string{"ch"}, "pass word 12\n"); err != nil {
		t.Fatalf("reset-password: %v", err)
	}
	if !loginOK(t, dir, "ch", "pass word 12") {
		t.Error("a password containing spaces should log in")
	}
}

func TestResetPasswordCommandNoNewlineAtEOF(t *testing.T) {
	// echo -n / printf '%s' sends no trailing newline; still readable.
	dir := resetEnvSubrewind(t)
	seedUser(t, dir, "ch", "password123")

	if _, _, err := run(t, []string{"ch"}, "brand-new-pw"); err != nil {
		t.Fatalf("reset-password: %v", err)
	}
	if !loginOK(t, dir, "ch", "brand-new-pw") {
		t.Error("a password without a trailing newline should log in")
	}
}

func TestResetPasswordCommandDataDirMissing(t *testing.T) {
	// A missing dir means a misconfigured path: never create it, and never ask for a
	// password first.
	_ = resetEnvSubrewind(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("SUBREWIND_DATA_DIR", missing)

	_, _, err := run(t, []string{"ch"}, "brand-new-pw\n")
	if err == nil || !strings.Contains(err.Error(), "data dir does not exist") {
		t.Fatalf("should report a missing data dir, got %v", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the data dir must not be created, yet it exists")
	}
}

func TestResetPasswordCommandEmptyDataDir(t *testing.T) {
	// The dir exists but holds no database: the server never started here, i.e. a
	// misconfigured SUBREWIND_DATA_DIR. The error must be actionable rather than a raw SQL
	// failure, and must leave nothing behind — SQLite would create an empty subrewind.db
	// that later looks like a real database.
	dir := resetEnvSubrewind(t)

	_, stderr, err := run(t, []string{"ch"}, "brand-new-pw\n")
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"no database file", "SUBREWIND_DATA_DIR"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got %q", want, err.Error())
		}
	}
	if strings.Contains(err.Error(), "SQL") || strings.Contains(err.Error(), "no such table") {
		t.Errorf("a raw database error must not reach the user, got %q", err.Error())
	}
	if strings.Contains(stderr, "new password") {
		t.Errorf("a bad database must not prompt for a password, stderr=%q", stderr)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		names := make([]string, len(left))
		for i, e := range left {
			names[i] = e.Name()
		}
		t.Errorf("a failed command must leave the data dir empty, but it left: %v", names)
	}
}

func TestResetPasswordCommandUnmigratedDatabase(t *testing.T) {
	// The file exists but is not a migrated SubRewind database (user_version = 0): a
	// half-finished migration, or an unrelated file with the same name.
	dir := resetEnvSubrewind(t)
	empty, err := infsq.Open(filepath.Join(dir, "subrewind.db")) // creates the file only
	if err != nil {
		t.Fatal(err)
	}
	_ = empty.Close()

	_, _, err = run(t, []string{"ch"}, "brand-new-pw\n")
	if err == nil || !strings.Contains(err.Error(), "has not been migrated") {
		t.Fatalf("should report an unmigrated database, got %v", err)
	}
	if strings.Contains(err.Error(), "no such table") {
		t.Errorf("a raw database error must not surface, got %q", err.Error())
	}
}

func TestResetPasswordCommandChecksDBBeforeReadingPassword(t *testing.T) {
	// Pin the order "check the database, then read the password": an input that errors on
	// any read must never be read when the database is bad.
	_ = resetEnvSubrewind(t) // empty dir → no database file
	boom := errors.New("stdin was read")
	err := runResetPassword([]string{"ch"}, erroringReader{boom}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no database file") {
		t.Fatalf("should report the database problem first, got %v", err)
	}
	if errors.Is(err, boom) {
		t.Error("stdin must not be read when the database is bad")
	}
}

// erroringReader fails every read with the given error.
type erroringReader struct{ err error }

func (r erroringReader) Read([]byte) (int, error) { return 0, r.err }

func TestReadNewPasswordInteractiveRequiresMatch(t *testing.T) {
	inputs := []string{"brand-new-pw", "brand-new-pw"}
	i := 0
	read := func() (string, error) {
		s := inputs[i]
		i++
		return s, nil
	}
	var prompt bytes.Buffer
	got, err := readNewPassword(read, true, &prompt)
	if err != nil || got != "brand-new-pw" {
		t.Fatalf("got %q, err=%v", got, err)
	}
	if !strings.Contains(prompt.String(), "repeat password") {
		t.Errorf("interactive mode should ask for a repeat, prompt=%q", prompt.String())
	}
}

func TestReadNewPasswordInteractiveMismatch(t *testing.T) {
	inputs := []string{"brand-new-pw", "brand-new-pX"}
	i := 0
	read := func() (string, error) {
		s := inputs[i]
		i++
		return s, nil
	}
	if _, err := readNewPassword(read, true, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "do not match") {
		t.Errorf("a mismatch should error, got err=%v", err)
	}
}

func TestReadNewPasswordNonInteractiveReadsOnce(t *testing.T) {
	calls := 0
	read := func() (string, error) {
		calls++
		return "brand-new-pw", nil
	}
	var prompt bytes.Buffer
	got, err := readNewPassword(read, false, &prompt)
	if err != nil || got != "brand-new-pw" {
		t.Fatalf("got %q, err=%v", got, err)
	}
	if calls != 1 {
		t.Errorf("non-interactive reads once, got %d reads", calls)
	}
	if strings.Contains(prompt.String(), "repeat password") {
		t.Error("non-interactive must not ask for a repeat")
	}
}

func TestLineReaderEmptyInput(t *testing.T) {
	// Empty stdin → io.EOF (runResetPassword wraps it as "read password").
	_, err := lineReader(strings.NewReader(""))()
	if !errors.Is(err, io.EOF) {
		t.Errorf("empty input should return io.EOF, got %v", err)
	}
}

func TestLineReaderStripsOnlyLineEnding(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abc\n", "abc"},
		{"abc\r\n", "abc"},   // Windows line ending
		{"abc", "abc"},       // no line ending
		{" a b \n", " a b "}, // surrounding spaces belong to the password
		{"\n", ""},           // empty line → empty password (readNewPassword rejects it)
	}
	for _, c := range cases {
		got, err := lineReader(strings.NewReader(c.in))()
		if err != nil || got != c.want {
			t.Errorf("lineReader(%q) = (%q, %v), want (%q, nil)", c.in, got, err, c.want)
		}
	}
}

func TestPasswordInputForNonFileIsNotInteractive(t *testing.T) {
	// A strings.Reader is not an *os.File, so it takes the non-interactive path.
	_, interactive := passwordInputFor(strings.NewReader(""), &bytes.Buffer{})
	if interactive {
		t.Error("a non-file input should be non-interactive")
	}
}
