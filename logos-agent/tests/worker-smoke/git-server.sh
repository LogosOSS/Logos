#!/bin/sh
set -eu

mkdir -p /tmp/repos
git init -b main /tmp/base
git -C /tmp/base -c user.email=test@example.invalid -c user.name=test commit --allow-empty -m Baseline
git clone --bare /tmp/base /tmp/repos/acceptance.git

cat > /tmp/repos/acceptance.git/hooks/post-receive <<'HOOK'
#!/bin/sh
cat >> /tmp/accepted-pushes
HOOK
chmod +x /tmp/repos/acceptance.git/hooks/post-receive
python3 /usr/local/lib/fixture_identity.py &
exec git daemon --export-all --enable=receive-pack --listen=0.0.0.0 --base-path=/tmp/repos /tmp/repos
