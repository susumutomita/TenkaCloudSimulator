#!/bin/bash
# The start script of the machine behind AWS CloudShell. It runs once, as root.
set -eu
useradd --create-home cloudshell-user
umask 077
cat > /etc/sudoers.d/cloudshell-user <<'SUDO'
cloudshell-user ALL=(ALL) NOPASSWD: ALL
Defaults env_keep += "AWS_ENDPOINT_URL AWS_REGION AWS_DEFAULT_REGION AWS_EXECUTION_ENV AWS_SSM_PLUGIN_ADDITIONAL_STREAM_HOSTS"
SUDO
umask 022
# The metadata address answers signed requests to every AWS service, and has the
# credentials of the person who opened CloudShell.
cat > /etc/profile.d/zz-cloudshell.sh <<'PROFILE'
export AWS_ENDPOINT_URL=http://169.254.169.254 AWS_REGION=@REGION@ AWS_DEFAULT_REGION=@REGION@ AWS_EXECUTION_ENV=CloudShell
export AWS_SSM_PLUGIN_ADDITIONAL_STREAM_HOSTS=169.254.169.254 # for `aws ssm start-session`
# The relay of the terminal starts a login shell as root. The person gets one of
# cloudshell-user, in the same control group, so that it ends with the terminal.
if [ "$(id -u)" = 0 ] && [ "$(cat /proc/$PPID/comm)" = tenkacloud-sess ]; then
  chown cloudshell-user "$(tty)"
  cd /home/cloudshell-user
  exec setpriv --reuid=cloudshell-user --regid=cloudshell-user --init-groups --reset-env /bin/bash --login -i
fi
PROFILE
imds=http://169.254.169.254
token=$(curl -fsS -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' $imds/latest/api/token)
curl -fsS -X PUT -H "X-aws-ec2-metadata-token: $token" $imds/_simulator/cloudshell
