#!/bin/bash
# init.sh — Scaffold DevOps project structure for backup-scheduler
set -e

echo "Scaffolding backup-scheduler..."

# Create directories
mkdir -p config
mkdir -p scripts
mkdir -p templates
mkdir -p docs
mkdir -p examples

# Create sample config
cat > config/default.yaml << 'EOF'
# Default configuration for backup-scheduler
version: "1.0"
environment: development
EOF

# Create Dockerfile
cat > Dockerfile << 'EOF'
FROM alpine:3.19
WORKDIR /app
COPY scripts/ ./scripts/
COPY config/ ./config/
RUN chmod +x ./scripts/*.sh 2>/dev/null || true
CMD ["/bin/sh"]
EOF

# Create docker-compose.yml
cat > docker-compose.yml << 'EOF'
version: "3.9"
services:
  app:
    build: .
    volumes:
      - ./config:/app/config
EOF

# .gitignore
cat > .gitignore << 'EOF'
*.env
.env*
*.tfstate
*.tfstate.backup
.terraform/
__pycache__/
*.log
EOF

echo "✅ backup-scheduler scaffold complete!"
