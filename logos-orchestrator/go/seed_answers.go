package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lib/pq"
	"golang.org/x/text/unicode/norm"
	"logos.local/gateway/answerreuse"
)

type seedEntry struct {
	Question string `json:"question"`
	Intent   string `json:"intent"`
	Answer   string `json:"answer"`
}

func readSeedEntries(input io.Reader) ([]seedEntry, error) {
	reader := bufio.NewReader(input)
	var entries []seedEntry
	for line := 1; ; line++ {
		data, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if strings.TrimSpace(data) != "" {
			var entry seedEntry
			if e := json.Unmarshal([]byte(data), &entry); e != nil {
				return nil, fmt.Errorf("line %d: invalid answer entry: %w", line, e)
			}
			entry.Intent = strings.TrimSpace(entry.Intent)
			if answerreuse.NormalizeQuestion(entry.Question) == "" || entry.Intent == "" || strings.TrimSpace(entry.Answer) == "" {
				return nil, fmt.Errorf("line %d: expected a question, intent and answer with non-empty text", line)
			}
			entries = append(entries, entry)
		}
		if err == io.EOF {
			return entries, nil
		}
	}
}

// A named seed file must be a regular file under the command's working directory.
func openSeedFile(name string) (*os.File, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if filepath.IsAbs(name) {
		name, err = filepath.Rel(dir, name)
		if err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular seed file")
	}
	return root.Open(name)
}

func verifySeedOwner(ctx context.Context, tx *sql.Tx, team, key int) error {
	if team != 0 {
		var id int
		err := tx.QueryRowContext(ctx, "SELECT id FROM teams WHERE id=$1 FOR SHARE", team).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("there is no team %d", team)
		}
		return err
	}
	var owner sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT team_id FROM api_keys WHERE id=$1 AND is_active FOR SHARE", key).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("there is no active API key %d", key)
	}
	if err == nil && owner.Valid {
		return fmt.Errorf("API key %d belongs to team %d. Use --team-id %d", key, owner.Int64, owner.Int64)
	}
	return err
}

// The operator CLI accepts its optional input file before, between or after flags.
func seedInputPath(flags *flag.FlagSet, args []string) (string, error) {
	var files []string
	flags.Func("file", "input file instead of the positional path, or - for stdin", func(path string) error {
		if path == "" {
			return errors.New("empty seed file name")
		}
		files = append(files, path)
		return nil
	})
	if end := slices.Index(args, "--"); end >= 0 {
		files = append(files, args[end+1:]...)
		args = args[:end]
	}
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return "", err
		}
		if flags.NArg() == 0 {
			break
		}
		files = append(files, flags.Arg(0))
		args = flags.Args()[1:]
	}
	switch len(files) {
	case 0:
		return "-", nil
	case 1:
		return files[0], nil
	default:
		return "", errors.New("specify at most one seed file")
	}
}

type seedOptions struct {
	Team    *int   `json:"team_id"`
	Key     *int   `json:"key_id"`
	Context string `json:"context"`
	File    string `json:"file"`
}

func parseSeedOptions(args []string, diagnostics io.Writer) (seedOptions, error) {
	var opts seedOptions
	if len(args) == 1 && args[0] == "--compat" {
		if err := json.Unmarshal([]byte(os.Getenv("LOGOS_SEED_REQUEST")), &opts); err != nil {
			return opts, errors.New("invalid seed request")
		}
		return opts, nil
	}
	flags := flag.NewFlagSet("logos-orchestrator seed-answers", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	team := flags.Int("team-id", 0, "team owning the answers")
	key := flags.Int("key-id", 0, "active API key without a team")
	name := flags.String("context", "", "context supplied in the Logos-Context request header")
	flags.Usage = func() {
		fmt.Fprintln(diagnostics, "Usage: logos-orchestrator seed-answers (--team-id ID | --key-id ID) --context NAME [FILE|-]")
		flags.PrintDefaults()
	}
	path, err := seedInputPath(flags, args)
	if err != nil {
		return opts, err
	}
	opts.Context, opts.File = *name, path
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "team-id":
			opts.Team = team
		case "key-id":
			opts.Key = key
		}
	})
	return opts, nil
}

func seedAnswers(ctx context.Context, args []string, input io.Reader, output, diagnostics io.Writer) error {
	opts, err := parseSeedOptions(args, diagnostics)
	if err != nil {
		return err
	}
	var team, key int
	switch {
	case opts.Team != nil && opts.Key == nil && *opts.Team > 0:
		team = *opts.Team
	case opts.Key != nil && opts.Team == nil && *opts.Key > 0:
		key = *opts.Key
	default:
		return errors.New("specify exactly one positive --team-id or --key-id")
	}
	path := opts.File
	if path == "" {
		return errors.New("empty seed file name")
	}
	scope, err := answerreuse.Scope(http.Header{"Logos-Context": {opts.Context}}, team, key)
	if err != nil {
		return err
	}
	if scope == "" {
		return errors.New("--context must not be blank")
	}
	if path != "-" {
		file, err := openSeedFile(path)
		if err != nil {
			return err
		}
		defer file.Close()
		input = file
	}
	entries, err := readSeedEntries(input)
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", dataSource())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := verifySeedOwner(ctx, tx, team, key); err != nil {
		return err
	}

	var stored int64
	if len(entries) > 0 {
		encoder, err := openEncoder()
		if err != nil {
			return err
		}
		defer encoder.Close()
		for _, entry := range entries {
			question := answerreuse.NormalizeQuestion(entry.Question)
			vector, err := encoder.Encode(ctx, norm.NFD.String("query: "+question))
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO answer_cache
				(context_id,question_raw,question_normalized,embedding,intent,answer_template,source)
				VALUES($1,$2,$3,$4,$5,$6,'seed') ON CONFLICT(context_id,question_normalized) DO NOTHING`,
				scope, entry.Question, question, pq.Float32Array(vector), entry.Intent, entry.Answer)
			if err != nil {
				return err
			}
			added, err := result.RowsAffected()
			if err != nil {
				return err
			}
			stored += added
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "%s: stored %d, already present %d\n", scope, stored, int64(len(entries))-stored)
	return err
}
