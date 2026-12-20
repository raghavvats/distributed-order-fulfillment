#!/bin/sh
# Alertmanager does not expand environment variables in its config, so the
# webhook URL is substituted at container start.
set -eu
url="${ALERT_WEBHOOK_URL:-http://host.docker.internal:8000/api/alerts/alertmanager}"
mkdir -p /tmp/alertmanager
sed "s#__ALERT_WEBHOOK_URL__#${url}#" /etc/alertmanager/alertmanager.yml.tmpl > /tmp/alertmanager/alertmanager.yml
exec /bin/alertmanager \
  --config.file=/tmp/alertmanager/alertmanager.yml \
  --storage.path=/alertmanager
