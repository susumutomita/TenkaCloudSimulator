#!/bin/bash
# Offline image builder for the Battle rehearsal guest (see ../README.md).
# NoCloud user-data for ONE throwaway boot of a COPY of the official AL2023 KVM
# image. It never runs in a Battle VM and never changes Battle UserData.
#
# Set these three values for the image release and relay overlay being built:
RELAY=http://10.0.2.2:8099   # repo_relay.py on the builder host, reached through QEMU user networking
GUID=707b7dfd96f868bd1650473d34d918a106283766d54260bc446abe9beefb6523   # mirror.list GUID of AL2023 2023.12.20261112
OVERLAY_SHA256=e898588dc4a0ab27a78f75dc7b175c9f9eaaa12aed553c7b42d08274095864d4   # session-overlay.py receipt
CARGO=/dev/vdc   # build_bundle.py --exercise adds this disk: empty in a first boot, filled in the second
WEB=/var/local/tenkacloud-offline-web

# An exercise whose start script needs the Internet gets the answers from
# offline_web.py. DIR holds its code, its CA and the recorded answers.
install_offline_web() { # DIR [RELAY]
  install -D -m 0755 $1/offline_web.py /usr/libexec/tenkacloud-offline-web
  install -m 0644 $1/ca.pem /etc/pki/ca-trust/source/anchors/tenkacloud-offline-web.pem
  update-ca-trust
  mkdir -p /etc/tenkacloud /etc/systemd/system/{docker,cloud-final}.service.d
  for name in HTTPS_PROXY HTTP_PROXY https_proxy http_proxy; do echo "$name=http://127.0.0.1:3128"; done > /etc/tenkacloud/offline-web.env
  for name in NO_PROXY no_proxy; do echo "$name=localhost,127.0.0.1,169.254.169.254,10.0.2.2"; done >> /etc/tenkacloud/offline-web.env
  echo AWS_CA_BUNDLE=/etc/pki/tls/certs/ca-bundle.crt >> /etc/tenkacloud/offline-web.env   # the AWS SDKs may bring their own
  sed 's/^/export /' /etc/tenkacloud/offline-web.env > /etc/profile.d/tenkacloud-offline-web.sh
  mkdir -p /etc/systemd/system.conf.d   # for the services that the start script makes
  (echo '[Manager]'; sed 's/.*/DefaultEnvironment="&"/' /etc/tenkacloud/offline-web.env) > /etc/systemd/system.conf.d/tenkacloud-offline-web.conf
  cat > /etc/systemd/system/tenkacloud-offline-web.service <<UNIT
[Unit]
Description=Recorded web answers for the start script of the exercise
[Service]
ExecStart=/usr/bin/python3 -I /usr/libexec/tenkacloud-offline-web $1 ${2:-}
ExecStartPost=/usr/bin/timeout 60 /bin/bash -c 'until (: </dev/tcp/127.0.0.1/3128) 2>/dev/null; do sleep 0.2; done'
PrivateTmp=yes
[Install]
WantedBy=multi-user.target
UNIT
  tee /etc/systemd/system/{docker,cloud-final}.service.d/tenkacloud-offline-web.conf <<UNIT
[Unit]
Wants=tenkacloud-offline-web.service
After=tenkacloud-offline-web.service
[Service]
EnvironmentFile=/etc/tenkacloud/offline-web.env
UNIT
  systemctl daemon-reload
}

# The engine for the DB instance of a stack, with an empty cluster. Its service
# runs only in a machine that gets settings for it (stack_database.py), before the
# start script. As on Amazon RDS, version 15 takes only encrypted connections and
# the superuser rdsadmin cannot connect over the network.
install_database() {
  local data=/var/lib/pgsql/tenkacloud locale=C.UTF-8
  $DNF install -y postgresql15-server openssl
  curl -fsS -o /usr/libexec/tenkacloud-database $RELAY/local/stack_database.py
  chmod 0755 /usr/libexec/tenkacloud-database
  if locale -a | grep -qix en_US.utf8; then locale=en_US.UTF-8; fi
  runuser -u postgres -- /usr/bin/initdb -D $data -U rdsadmin -E UTF8 --locale=$locale --auth=reject
  echo "include_if_exists = 'tenkacloud.conf'" >> $data/postgresql.conf
  echo 'tenkacloud postgres rdsadmin' >> $data/pg_ident.conf
  printf '%s\n' 'local all rdsadmin peer map=tenkacloud' 'hostssl all rdsadmin 0.0.0.0/0 reject' 'hostssl all all 0.0.0.0/0 scram-sha-256' > $data/pg_hba.conf
  cat > /etc/systemd/system/tenkacloud-database.service <<UNIT
[Unit]
Description=PostgreSQL of the DB instance in the stack of this machine
Wants=network-online.target
After=network-online.target cloud-init.service
Before=cloud-final.service
[Service]
Type=notify
User=postgres
RuntimeDirectory=tenkacloud-database
RuntimeDirectoryMode=0700
ExecCondition=+/usr/libexec/tenkacloud-database settings
ExecStart=/usr/bin/postgres -D $data
ExecStartPost=+/usr/libexec/tenkacloud-database ready
ExecReload=/bin/kill -HUP \$MAINPID
KillSignal=SIGINT
TimeoutStartSec=240
Restart=on-failure
[Install]
WantedBy=multi-user.target
UNIT
  mkdir -p /etc/systemd/system/cloud-final.service.d
  printf '%s\n' '[Unit]' 'Wants=tenkacloud-database.service' 'After=tenkacloud-database.service' > /etc/systemd/system/cloud-final.service.d/tenkacloud-database.conf
  systemctl daemon-reload
  systemctl enable tenkacloud-database
}

# Runs the exercise's own start script once, in a copy of the image that is thrown
# away, and keeps on the cargo disk what the script got from outside: packages,
# web answers, and the images and build cache of Docker without its containers.
record_exercise() {
  mkfs.xfs -q -L tc-exercise $CARGO
  mount $CARGO /mnt
  mkdir /mnt/web /mnt/rpm
  for name in offline_web.py ca.pem ca.key; do curl -fsS -o /mnt/web/$name $RELAY/local/$name; done
  curl -fsS -o /root/exercise.sh $RELAY/local/exercise.sh
  install_offline_web /mnt/web ${RELAY#http://}
  systemctl start tenkacloud-offline-web
  echo keepcache=1 >> /etc/dnf/dnf.conf
  sed -i 's/^enabled *= *1/enabled=0/' $(ls /etc/yum.repos.d/*.repo | grep -v tenkacloud-builder)
  # No AWS here, and never that of this machine: a script that calls it stops, and
  # what it fetches from the Internet after that call is not recorded.
  ip route add unreachable 169.254.169.254
  (set -a; . /etc/tenkacloud/offline-web.env; AWS_ACCESS_KEY_ID=none AWS_SECRET_ACCESS_KEY=none; set +a; cd /; exec bash /root/exercise.sh) ||
    { test -f /mnt/web/aws-called && echo "RECORDER-AWS the script stopped at its call to $(cat /mnt/web/aws-called)"; }
  rm -f /mnt/web/aws-called
  find /var/cache/dnf -name '*.rpm' -exec cp -v -t /mnt/rpm/ {} +
  if systemctl is-active -q docker; then
    docker image ls --digests
    docker ps -aq | xargs -r docker rm -f -v
    docker volume prune -af
    docker network prune -f
    systemctl stop docker.socket docker containerd
    for state in docker containerd; do
      test ! -d /var/lib/$state || tar -C /var/lib --xattrs --xattrs-include='*' -cf /mnt/$state.tar $state
    done
  fi
  journalctl -u tenkacloud-offline-web -o cat | tail -40
  systemctl stop tenkacloud-offline-web
  du -sh /mnt/*
  umount /mnt
}

finish() { # MESSAGE
  sync
  echo "$1 $(date -u +%FT%TZ)"
  exit 0
}

power_off() {
  # Close the pipe and let the console writer drain before the guest powers off.
  exec >/dev/null 2>&1
  wait "$CONSOLE" || true
  poweroff
}

main() {
  # serial-getty@ttyS0 can start while this runs and hang up every descriptor
  # already open on the port, so a descriptor opened here once loses the rest of
  # the console log, BUILDER-DONE included. Open the port again for each line.
  exec > >(while IFS= read -r line || [ -n "$line" ]; do
    printf '%s\n' "$line"
    printf '%s\n' "$line" 2>/dev/null >/dev/ttyS0 || true
  done) 2>&1
  CONSOLE=$!
  trap power_off EXIT
  set -eux
  echo "BUILDER-START $(date -u +%FT%TZ)"
  OFFLINE=/var/local/tenkacloud-offline-repo
  cat /etc/os-release
  uname -r
  getenforce || true
  cat /proc/cmdline
  ls -la /etc/yum.repos.d
  cat /etc/yum.repos.d/*.repo
  cat /etc/dnf/vars/* || true
  rpm -qa | sort > /root/rpm-before.txt
  wc -l /root/rpm-before.txt
  rpm -q qemu-guest-agent nginx python3 cloud-init createrepo_c || true
  ip -br addr
  ls -la /etc/systemd/network || true

  cat > /etc/yum.repos.d/tenkacloud-builder.repo <<REPO
[tenkacloud-builder]
name=Loopback relay of the official AL2023 core repository (build time only)
baseurl=$RELAY/cdn/al2023/core/guids/$GUID/x86_64/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-amazon-linux-2023
REPO
  if [ -b $CARGO ] && ! blkid $CARGO; then
    record_exercise
    finish RECORDER-DONE
  fi
  DNF="dnf --disablerepo=* --enablerepo=tenkacloud-builder --setopt=install_weak_deps=False"

  # Every installation would index all manual pages again, for minutes under TCG, and
  # the power-off below would leave that work to the first start of every machine.
  sed -i 's/^SERVICE=.*/SERVICE="no"/' /etc/sysconfig/man-db
  grep -qx 'SERVICE="no"' /etc/sysconfig/man-db

  # Control-plane prerequisite: the private QGA channel (analogous to a preinstalled agent).
  $DNF install -y qemu-guest-agent
  systemctl cat qemu-guest-agent || true
  # Run Command needs guest-exec/guest-exec-status; this release ships no RPC filter.
  if grep -Eq '^(QEMU_GA_ARGS|BLACKLIST_RPC|FILTER_RPC_ARGS)=.*guest-exec' /etc/sysconfig/qemu-ga; then
    echo "guest-exec is filtered in this image release"; exit 1
  fi
  systemctl enable qemu-guest-agent || true
  # AWS publishes the plugin outside of the repository. build_bundle.py has checked it.
  curl -fsS -o /root/session-manager-plugin.rpm $RELAY/local/session-manager-plugin.rpm
  rpm -i /root/session-manager-plugin.rpm
  rm -f /root/session-manager-plugin.rpm
  session-manager-plugin --version
  cat /usr/lib/udev/rules.d/*qemu-guest-agent* || true
  install_database

  # Offline repository holding exactly what the unchanged Battle UserData installs
  # (nginx and its missing dependencies; python3 ships in the base image).
  # dnf deletes --downloadonly packages after its next successful transaction, so
  # every other transaction happens first and the RPMs are copied out of dnf's view.
  $DNF install -y createrepo_c
  mkdir -p $OFFLINE /root/offline-download
  $DNF install -y --downloadonly --downloaddir=/root/offline-download nginx python3
  cp -v /root/offline-download/*.rpm $OFFLINE/
  rm -rf /root/offline-download
  if [ -b $CARGO ]; then
    mount -o ro $CARGO /mnt
    # None, if the script installed nothing. With +, find fails when cp does.
    find /mnt/rpm -name '*.rpm' -exec cp -v -t $OFFLINE/ {} +
    for state in docker containerd; do
      test ! -f /mnt/$state.tar || tar -C /var/lib --xattrs --xattrs-include='*' -xpf /mnt/$state.tar
    done
    cp -r /mnt/web $WEB
    chmod 0700 $WEB
    umount /mnt
    install_offline_web $WEB
    systemctl enable tenkacloud-offline-web
  fi
  rpm -K $OFFLINE/*.rpm
  createrepo_c $OFFLINE
  ls -la $OFFLINE
  test "$(ls $OFFLINE/*.rpm | wc -l)" -ge 4
  rpm -e createrepo_c createrepo_c-libs
  rm -f /etc/yum.repos.d/tenkacloud-builder.repo
  for f in /etc/yum.repos.d/*.repo; do sed -i 's/^enabled *= *1/enabled=0/' "$f"; done
  cat > /etc/yum.repos.d/tenkacloud-offline.repo <<REPO
[tenkacloud-offline]
name=Offline subset of the official AL2023 core repository (signature-checked)
baseurl=file://$OFFLINE
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-amazon-linux-2023
metadata_expire=never
REPO
  dnf clean all
  dnf repolist -v | head -40
  rpm -q nginx && { echo "nginx must not be preinstalled"; exit 1; } || true
  # The offline repository must resolve exactly what the Battle UserData asks for.
  dnf -q repoquery --available nginx | grep -q '^nginx-'
  dnf install -y --assumeno nginx python3 2>&1 | tee /root/dryrun.txt || true
  grep -q 'nginx-core' /root/dryrun.txt
  rm -f /root/dryrun.txt

  # Reviewed guest-only session relay overlay (scripts/guest-image/SESSION-IMAGE.md).
  curl -fsS -o /root/session-overlay.tar $RELAY/local/session-overlay.tar
  echo "$OVERLAY_SHA256  /root/session-overlay.tar" | sha256sum -c
  tar -C / --no-same-owner -xf /root/session-overlay.tar
  rm -f /root/session-overlay.tar
  restorecon -Rv /usr/libexec/tenkacloud-session-relay /usr/lib/systemd/system/tenkacloud-session-relay.service /etc/tenkacloud /etc/systemd/system/multi-user.target.wants /usr/share/licenses/tenkacloud-session-relay || true
  ls -laZ /usr/libexec/tenkacloud-session-relay /etc/tenkacloud/session-relay-image /etc/systemd/system/multi-user.target.wants/
  sha256sum /usr/libexec/tenkacloud-session-relay

  rpm -qa | sort > /root/rpm-after.txt
  diff /root/rpm-before.txt /root/rpm-after.txt || true
  rm -f /root/rpm-before.txt /root/rpm-after.txt
  systemd-analyze || true
  systemd-analyze blame | head -25 || true
  ls -la /etc/systemd/network || true
  rm -f /etc/systemd/network/*cloud-init* || true
  cat /etc/hostname || true
  rm -f /etc/hostname
  cloud-init clean --logs
  # The same disk starts many machines, on the computers of other people too: each
  # makes its own keys and its own id at its first start.
  rm -f /etc/ssh/ssh_host_* /var/lib/systemd/random-seed
  : > /etc/machine-id
  local package='PACKAGE %{NAME}\t%{VERSION}-%{RELEASE}\t%{LICENSE}\t%{SOURCERPM}\n'
  (rpm -qa --qf "$package"; rpm -qp --qf "$package" $OFFLINE/*.rpm) | sort -u > /root/packages.txt
  cat /root/packages.txt
  echo "PACKAGES $(wc -l < /root/packages.txt)"
  rm -f /root/packages.txt
  # Give the space of the deleted files back, or they stay in the disk that is downloaded.
  sync
  fstrim -v /
  finish BUILDER-DONE
}
main
