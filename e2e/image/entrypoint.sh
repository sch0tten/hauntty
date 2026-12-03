#!/bin/bash
# Entrypoint of the e2e image. Everything a container needs is copied into
# /e2e by run.sh before the container starts; nothing is bind-mounted from the
# machine that runs the suite.
#
#   node    /e2e/ssh_host_ed25519_key[.pub]  the estate's host key (one per run)
#           /e2e/authorized_keys             the run's client public key
#           /e2e/provision.sh                this node's facts (generated)
#   client  /e2e/id_ed25519                  the run's client private key
#           /e2e/ssh_config, /e2e/known_hosts
set -euo pipefail

role="${1:-node}"

install_ssh_dir() { # <user-home>
  install -d -m 0700 -o ops -g ops "$1/.ssh"
}

case "$role" in
node)
  install -m 0600 -o root -g root /e2e/ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
  install -m 0644 -o root -g root /e2e/ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub
  install_ssh_dir /home/ops
  install -m 0600 -o ops -g ops /e2e/authorized_keys /home/ops/.ssh/authorized_keys

  # IPv4 only, key only, one login: the listener set of a node is part of the
  # answer key, so sshd must not add a tcp6 row on engines that enable IPv6.
  cat > /etc/ssh/sshd_config.d/e2e.conf <<'EOF'
AddressFamily inet
ListenAddress 0.0.0.0
HostKey /etc/ssh/ssh_host_ed25519_key
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
AllowUsers ops
UsePAM no
PrintMotd no
EOF

  bash /e2e/provision.sh
  touch /run/e2e-ready
  exec /usr/sbin/sshd -D -e
  ;;
client)
  install_ssh_dir /home/ops
  install -m 0600 -o ops -g ops /e2e/id_ed25519 /home/ops/.ssh/id_ed25519
  install -m 0600 -o ops -g ops /e2e/ssh_config /home/ops/.ssh/config
  install -m 0644 -o ops -g ops /e2e/known_hosts /home/ops/.ssh/known_hosts
  install -d -m 0755 -o ops -g ops /work
  # A second account on the client (svc), which the driver plays through
  # sudo: another local user of the operator's machine. ops may run commands
  # as svc and as nobody else.
  printf 'ops ALL=(svc) NOPASSWD: ALL\n' > /etc/sudoers.d/e2e-client
  chmod 0440 /etc/sudoers.d/e2e-client
  # The driver refuses to run where this marker is missing (see harness_test.go).
  touch /run/e2e-client /run/e2e-ready
  exec sleep infinity
  ;;
*)
  echo "e2e-entrypoint: unknown role '$role' (node|client)" >&2
  exit 64
  ;;
esac
