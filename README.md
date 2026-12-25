# backup-scheduler

Backs up MySQL databases and directories to S3 on a schedule, keeps a number of
daily, weekly and monthly copies, and answers the question most backup scripts
leave open: **can it be restored?**

```
$ backup drill
2026/12/25 06:13:33 shop: daily/shop_2026-12-25_121333.sql.gz restores: tables: 3, and a dump of the copy is identical
2026/12/25 06:13:33 app_storage: daily/app_storage_2026-12-25_121333.tar.gz restores: 6 files
```

`backup drill` downloads the newest backup, loads it into a scratch database,
dumps that database again and compares the two dumps line by line. It fails if
something is lost or changed on the way, if a file is damaged, and also if the
newest backup is older than the schedule allows.

## Install

```bash
go install github.com/kasidit-wansudon/backup-scheduler/cmd/backup@latest
```

Go 1.26, Linux or macOS. For databases, `mysql` and `mysqldump` of MySQL 8 must be
in the `PATH`.

## Try it

Without AWS or a database: this backs up the repository into a directory next to it.

```bash
git clone https://github.com/kasidit-wansudon/backup-scheduler && cd backup-scheduler
mkdir backups
go run ./cmd/backup run     --config examples/files.yaml
go run ./cmd/backup list    --config examples/files.yaml
go run ./cmd/backup drill   --config examples/files.yaml
go run ./cmd/backup restore --config examples/files.yaml --files source --into /tmp/restored
```

For your own, copy [backup.example.yaml](backup.example.yaml) to `backup.yaml`. It
shows every setting. `${NAME}` is taken from the environment, and a variable that
is not set is an error, as is a misspelled setting. S3 credentials come from the
usual places of the AWS SDK.

## Commands

| | |
|---|---|
| `backup run` | back up everything now; exit code 1 if anything failed |
| `backup run --dry-run` | show which files would be stored and which deleted |
| `backup serve` | stay in the foreground and run on `schedule`; a run missed while the machine was off is made up for at the start |
| `backup list --db shop` | what is stored |
| `backup restore --db shop --date 2026-04-10 --into shop_check` | load that day's backup into another database |
| `backup restore --files app_storage --into /srv/restored` | extract the newest one into an empty directory |
| `backup drill` | restore the newest backups to a scratch place and compare |
| `backup url --db shop --expires 1h` | a temporary download link (S3 only) |
| `backup config validate` | check the configuration |

`restore` without `--into` goes to the original database. If that has tables, it
stops unless you add `--overwrite`; tables that are not in the backup stay.

The account that makes the backups can only read, so a database is restored with
another one, and to another server if the old one is gone:

```bash
export BACKUP_RESTORE_PASSWORD=...
backup restore --db shop --into shop_check --user root
backup restore --db shop --host new-db.example.com --user root
```

It has to be an administrator, because views, triggers and procedures keep the
account that has defined them.

## What is kept

```
daily/shop_2026-04-11_020000.sql.gz
weekly/shop_2026-04-06_020000.sql.gz      the first successful one of ISO week 15
monthly/shop_2026-04-01_020000.sql.gz     the first successful one of April
```

- `daily: 7` keeps the seven newest *days that have a backup*. Ten runs by hand in
  one afternoon push nothing out, and after a month of failures the last good
  backups are still there.
- Old copies of a source are deleted only after its new backup is stored in every tier.
- Only files whose whole name fits are touched: `shop` never deletes `shop_eu`.

## Things that go wrong quietly

These are the cases the program was built around:

- **Missing procedures and triggers.** If the backup account lacks a right,
  `mysqldump` leaves triggers and stored procedures out *and ends with exit code 0*.
  The grants are checked before every dump, and the error names the missing one.
- **Restoring a copy changes the original.** Around triggers and routines
  `mysqldump` writes ``ALTER DATABASE `shop` CHARACTER SET ...`` with the original
  name. The name is replaced when loading into another database.
- **Half a dump, half a restore.** Both the exit code and the last line of a dump are
  checked, and a `mysql` that is killed without a message while it loads one is an error.
- **An empty directory.** An unmounted volume contains no files; that is an error, not
  a good backup of nothing. The same goes for a `local` target that is not there.
- **Files that change while they are read.** A growing log is cut at the size it had,
  a shrinking one is filled up and reported, so the rest of the archive stays readable.
- **Passwords.** They go to the MySQL programs in a file with mode 0600, not on the
  command line. Webhook addresses are kept out of error messages.

## Database accounts

```sql
CREATE USER backup@'%' IDENTIFIED BY '...';
GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON shop.* TO backup@'%';
GRANT SHOW_ROUTINE ON *.* TO backup@'%';   -- before MySQL 8.0.20: SELECT ON *.*
```

The drill needs a server that is **not production**, of the same MySQL version: a
dump is a program, and it is executed there. Give it an administrator on that server.
It uses databases called `drill_<name>`, refuses one that exists already, and
drops what it has created. If a backup contains events, the drill insists on
`event_scheduler=OFF`, otherwise the copy would start to run them.

## Limits

- Tables that are not InnoDB are not part of the consistent snapshot, and a schema
  change during a dump can make it fail. That is `mysqldump --single-transaction`.
- The drill compares two dumps. What `mysqldump` cannot express, such as the last
  digits of a `FLOAT`, it cannot see.
- For directories the drill checks the checksum and extracts everything. It does not
  compare with the live files, which have changed since.
- Full backups only: no increments and no point-in-time recovery. Dumps are the wrong
  tool for databases that take hours to load.
- `tmp_dir` needs room for the largest compressed backup, twice for a database drill,
  and for the extracted files in a drill of a directory.
- Files are encrypted by S3 (`encrypt` or `kms_key`), not by this program.
- One run or drill at a time on a machine. A second one fails at once and says so, so
  do not start the drill at the hour of the backup.
- A restore that is killed (`kill -9`, power) leaves the downloaded backup in `tmp_dir`.
- Archives keep modes and times, and the owner when `root` restores. Hard links become
  separate files; ACLs and extended attributes are not kept.
- MariaDB is not supported. Times that a clock change skips are not run that day.

## Tests

```bash
go test ./...
BACKUP_TEST_MYSQL=root@127.0.0.1:3306 go test ./...   # with a throwaway MySQL 8 server
```

The first line skips the tests that need MySQL. S3 is tested against
[gofakes3](https://github.com/johannesboyne/gofakes3) in the test process, and by hand
against `rclone serve s3`, which checks signatures; it has not been run against AWS
itself. The MySQL tests were run with server 8.4 and the client programs of 9.6, on
macOS; for Linux the program has only been compiled so far.

## License

[MIT](LICENSE)
