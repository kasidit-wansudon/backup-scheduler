# backup-scheduler

Automated MySQL and file backup to AWS S3 with configurable retention rotation (daily/weekly/monthly).

[![Go Version](https://img.shields.io/badge/Go-1.21+-blue)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

## Features

- MySQL dump via `mysqldump` (per database or all databases)
- File/directory backup via tar + gzip
- Upload to S3 with server-side encryption
- Retention: keep N daily, M weekly, P monthly
- Slack/DingTalk notification on success/failure
- Cron schedule configuration
- Dry-run mode
- S3 presigned URL for manual download

## Installation

```bash
go install github.com/kasidit-wansudon/backup-scheduler/cmd/backup@latest
```

## Configuration

```yaml
# backup.yaml
schedule: "0 2 * * *"   # 2 AM daily (cron expression)
timezone: "Asia/Bangkok"
tmp_dir: /tmp/backups

databases:
  - name: production_db
    host: db.example.com
    port: 3306
    user: backup_user
    password: "${DB_BACKUP_PASSWORD}"
    database: myapp_production
    compress: true

  - name: staging_db
    host: staging-db.example.com
    database: myapp_staging

files:
  - name: app_storage
    path: /var/www/app/storage
    exclude: ["cache/*", "logs/*"]

  - name: nginx_configs
    path: /etc/nginx/sites-available

s3:
  bucket: my-backups-bucket
  region: ap-southeast-1
  prefix: backups/
  encrypt: true

retention:
  daily: 7
  weekly: 4
  monthly: 3

notify:
  slack_webhook: "${SLACK_WEBHOOK}"
  on: [success, failure]
```

## Retention Logic

```
Naming convention:
  daily/   production_db_2026-04-11_020000.sql.gz
  weekly/  production_db_2026-W15_020000.sql.gz
  monthly/ production_db_2026-04_020000.sql.gz

Rotation: after each backup, delete old files exceeding retention count
```

## CLI Commands

```bash
# Run backup now
backup run

# Run dry-run (no actual backup)
backup run --dry-run

# List S3 backups
backup list --db production_db

# Restore from S3
backup restore --db production_db --date 2026-04-10

# Validate config
backup config validate
```

## Related Projects

- [aws-infra-terraform](https://github.com/kasidit-wansudon/aws-infra-terraform)
- [secret-rotator](https://github.com/kasidit-wansudon/secret-rotator)

## License

MIT
