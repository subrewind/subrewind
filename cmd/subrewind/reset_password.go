// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/config"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// reset-password sets a new password for an account without knowing the old one; the owner
// runs it on the server.
//
//	subrewind reset-password <username>               interactive: asks twice, no echo
//	echo "$PW" | subrewind reset-password <username>  non-interactive: one line from stdin
//
// The password never goes through argv — it would land in shell history and show up in ps.
// No extra authorization: this is a single-user system, and anyone who can run this command
// can already read and write the data dir.
//
// Prompts and errors go to stderr; stdout carries only the result line, so redirecting
// stdout yields just that. Reset semantics live on application.IdentityService.ResetPassword.

// passwordReader abstracts where the password comes from, so tests can drive it.
type passwordReader func() (string, error)

func runResetPassword(args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("usage: subrewind reset-password <username>")
	}
	username := args[0]

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// A missing data dir means a misconfigured path — an account implies the dir exists, so
	// unlike serve this command never creates it.
	if _, err := os.Stat(cfg.DataDir); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("data dir does not exist: %s (check that SUBREWIND_DATA_DIR points at the dir the server uses)",
			cfg.DataDir)
	} else if err != nil {
		return err
	}
	// Check the db file exists before opening it: SQLite would create an empty one, leaving a
	// bogus subrewind.db behind that later looks like a real database.
	dbPath := filepath.Join(cfg.DataDir, "subrewind.db")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no database file (%s) in %s. The server must have started at least once to hold accounts; "+
			"if it runs from another dir, point SUBREWIND_DATA_DIR there", filepath.Base(dbPath), cfg.DataDir)
	} else if err != nil {
		return err
	}
	db, err := infsq.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// Validate the database before reading any password; whether the user exists is
	// ResetPassword's call.
	if err := requireMigrated(db, cfg.DataDir); err != nil {
		return err
	}
	svc := passwordOnlyIdentityService(db)

	read, interactive := passwordInputFor(stdin, stderr)
	newPw, err := readNewPassword(read, interactive, stderr)
	if err != nil {
		return err
	}
	if _, err := svc.ResetPassword(context.Background(), username, newPw); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("no account named %q", username)
		}
		return err
	}
	_, _ = fmt.Fprintf(stdout, "password reset for %s. Every credential issued to that account is now invalid; "+
		"all devices must log in again with the new password.\n", username)
	return nil
}

// requireMigrated confirms the database has been migrated (PRAGMA user_version > 0). The file
// exists by the time we get here, so version 0 means it is not a migrated SubRewind database:
// a half-finished migration, or an unrelated file with the same name.
func requireMigrated(db *sql.DB, dataDir string) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read database version failed (is %s a SubRewind database?): %w", dataDir, err)
	}
	if version == 0 {
		return fmt.Errorf("the database in %s has not been migrated and holds no accounts; start the server once first",
			dataDir)
	}
	return nil
}

// passwordOnlyIdentityService builds an IdentityService that can only change passwords. The
// nil issuer is deliberate: this command issues no tokens, and loading the signing key would
// mean touching dataDir/secrets/. The returned service panics on IssueToken / RenewToken /
// VerifyToken, so keep it inside this file.
func passwordOnlyIdentityService(db *sql.DB) *application.IdentityService {
	return application.NewIdentityService(infsq.NewUserRepository(db), infauth.NewArgon2Hasher(),
		nil, domain.RealClock(), identity.TokenPolicy{})
}

// passwordInputFor picks how to read the password: term (no echo) when stdin is a terminal,
// otherwise line-based. interactive reports that a human is typing. prompt is where prompts
// and the compensating newline go — never os.Stdout / os.Stderr here.
func passwordInputFor(stdin io.Reader, prompt io.Writer) (read passwordReader, interactive bool) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return func() (string, error) {
			line, err := term.ReadPassword(int(f.Fd()))
			if err != nil {
				return "", err
			}
			_, _ = fmt.Fprintln(prompt)
			return string(line), nil
		}, true
	}
	return lineReader(stdin), false
}

// lineReader strips only the trailing \n and \r: a password may contain spaces.
func lineReader(r io.Reader) passwordReader {
	br := bufio.NewReader(r)
	return func() (string, error) {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if line == "" && errors.Is(err, io.EOF) {
			return "", io.EOF
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
}

// readNewPassword reads and validates the new password. Interactive mode asks twice and
// compares: without echo a typo is invisible. Non-interactive mode reads a single line — a
// pipe carries one password, and the mode comes from "is stdin a terminal", not from a
// failed second read.
func readNewPassword(read passwordReader, interactive bool, prompt io.Writer) (string, error) {
	promptText := "new password (one line from stdin): "
	if interactive {
		promptText = "new password: "
	}
	_, _ = fmt.Fprint(prompt, promptText)

	first, err := read()
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if first == "" {
		return "", errors.New("password must not be empty")
	}
	if !identity.ValidatePassword(first) {
		return "", errors.New("password must be 8-256 characters")
	}
	if !interactive {
		return first, nil
	}

	_, _ = fmt.Fprint(prompt, "repeat password: ")
	second, err := read()
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if second != first {
		return "", errors.New("passwords do not match")
	}
	return first, nil
}
