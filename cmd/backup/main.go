// Command backup dumps MySQL databases and directories to S3 on a schedule,
// rotates old copies, and checks that they can be restored.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/kasidit-wansudon/backup-scheduler/internal/backup"
)

const usage = `usage: backup COMMAND [--config backup.yaml] [options]

  run [--dry-run]                       back up everything now
  serve                                 stay and run on the schedule
  list [--db NAME | --files NAME]       show the stored backups
  restore --db NAME [--date DATE] [--into DATABASE] [--overwrite]
          [--host HOST [--port PORT]] [--user NAME]
  restore --files NAME [--date DATE] --into DIRECTORY
  drill [--db NAME | --files NAME]      restore the newest backups to a scratch place and compare
  url --db NAME | --files NAME [--date DATE] [--expires 1h]
  config validate                       check the configuration file

DATE is 2026-04-10 or, for one of several on a day, 2026-04-10_020000. Without
it the newest backup is taken. The password for --user is read from the variable
BACKUP_RESTORE_PASSWORD.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "backup:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return nil
	}
	command, args := args[0], args[1:]
	if command == "config" {
		if len(args) == 0 || args[0] != "validate" {
			return errors.New("the command is: config validate")
		}
		args = args[1:]
	}

	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "backup.yaml", "configuration file")
	var db, files, date, into string
	var dryRun, overwrite bool
	var expires time.Duration
	var at backup.Server // to restore to
	source := func() { fs.StringVar(&db, "db", "", "a database"); fs.StringVar(&files, "files", "", "a file source") }
	switch command {
	case "run":
		fs.BoolVar(&dryRun, "dry-run", false, "only show what would be stored and deleted")
	case "serve", "config":
	case "list", "drill":
		source()
	case "restore":
		source()
		fs.StringVar(&date, "date", "", "day of the backup")
		fs.StringVar(&into, "into", "", "database or directory to restore to")
		fs.BoolVar(&overwrite, "overwrite", false, "replace the tables of a database that has some")
		fs.StringVar(&at.Host, "host", "", "restore to this server instead of the configured one")
		fs.IntVar(&at.Port, "port", 3306, "port of --host")
		fs.StringVar(&at.User, "user", "", "log in as this user, with the password in BACKUP_RESTORE_PASSWORD")
	case "url":
		source()
		fs.StringVar(&date, "date", "", "day of the backup")
		fs.DurationVar(&expires, "expires", time.Hour, "how long the link works, at most 168h")
	default:
		return fmt.Errorf("unknown command %q, see backup help", command)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if db != "" && files != "" {
		return errors.New("--db and --files exclude each other")
	}
	name := db + files
	if name == "" && (command == "restore" || command == "url") {
		return errors.New("--db NAME or --files NAME is needed")
	}

	cfg, err := backup.LoadConfig(*config)
	if err != nil {
		return err
	}
	if command == "config" {
		fmt.Fprintln(stdout, *config, "is valid")
		return nil
	}
	store, err := backup.OpenStore(ctx, cfg)
	if err != nil {
		return err
	}
	b := backup.New(cfg, store, log.New(stderr, "", log.LstdFlags))

	switch command {
	case "run":
		if dryRun {
			return b.Plan(ctx, stdout)
		}
		return b.Run(ctx)
	case "serve":
		return b.Serve(ctx)
	case "drill":
		return b.Drill(ctx, name)
	case "restore":
		if files != "" {
			return b.RestoreFiles(ctx, files, date, into)
		}
		if at.User != "" {
			var ok bool
			if at.Password, ok = os.LookupEnv("BACKUP_RESTORE_PASSWORD"); !ok {
				return errors.New("--user needs its password in the environment variable BACKUP_RESTORE_PASSWORD")
			}
		}
		return b.RestoreDatabase(ctx, db, date, into, overwrite, at)
	case "url":
		link, err := b.URL(ctx, name, date, expires)
		if err == nil {
			fmt.Fprintln(stdout, link)
		}
		return err
	}
	return list(ctx, b, name, stdout)
}

func list(ctx context.Context, b *backup.Backup, name string, stdout io.Writer) error {
	catalog, err := b.Catalog(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SOURCE\tTIME\tTIER\tSIZE\tKEY")
	seen := map[string]bool{}
	for _, o := range catalog {
		if seen[o.Source] || name != "" && o.Source != name {
			continue
		}
		seen[o.Source] = true
		for _, o := range catalog.Of(o.Source) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", o.Source, o.At.Format(time.DateTime), o.Tier, backup.Bytes(o.Size), o.Key)
		}
	}
	return w.Flush()
}
