#!/bin/sh
# Production Ergo entrypoint. Authentication is enabled only after jkp has
# created its bootstrap operator account and marked the persistent volume.
set -eu

CONF=/ircd/ircd.yaml
OPER_FILE=/run/secrets/jkp_oper_pw
if [ ! -r "$OPER_FILE" ]; then
    echo "jkp: required Ergo operator secret is unavailable" >&2
    exit 1
fi
OPER_PW=$(cat "$OPER_FILE")
if [ -z "$OPER_PW" ]; then
    echo "jkp: Ergo operator secret is empty" >&2
    exit 1
fi

# Always derive the config from Ergo's versioned defaults. The persistent
# marker distinguishes the private bootstrap phase from the hardened service.
ENCRYPTED=$(/ircd-bin/ergo genpasswd <<EOF
$OPER_PW
EOF
)
awk -v enc="$ENCRYPTED" '
  BEGIN {
    orig = "\"$2a$04$0123456789abcdef0123456789abcdef0123456789abcdef01234\""
    repl = "\"" enc "\""
    hardened = (system("test -f /ircd/.jkp-hardened") == 0)
  }
  {
    line = $0
    out = ""
    while ((i = index(line, orig)) > 0) {
      out = out substr(line, 1, i - 1) repl
      line = substr(line, i + length(orig))
    }
    print out line
  }
  ' /ircd-bin/default.yaml \
  | sed 's|path: languages|path: /ircd-bin/languages|' \
  | sed 's|"127.0.0.1:6667":|":6667":|' \
  | awk '
      BEGIN { hardened = (system("test -f /ircd/.jkp-hardened") == 0) }
      /^[^ #]/ { section=$1; sub(":$", "", section); registration=0; requiresasl=0 }
      section == "accounts" && /^    registration:/ { registration=1; requiresasl=0 }
      section == "accounts" && /^    require-sasl:/ { registration=0; requiresasl=1 }
      section == "accounts" && /^    nick-reservation:/ { registration=0; requiresasl=0; nickreservation=1 }
      section == "accounts" && registration && /^        enabled:/ && hardened { sub(/:.*/, ": false") }
      section == "accounts" && requiresasl && /^        enabled:/ && hardened { sub(/:.*/, ": true") }
      section == "accounts" && nickreservation && /^        method:/ && hardened { sub(/:.*/, ": strict") }
      section == "accounts" && nickreservation && /^        force-nick-equals-account:/ && hardened { sub(/:.*/, ": true") }
      section == "channels" && /^    operator-only-creation:/ && hardened { sub(/:.*/, ": true") }
      section == "server" && /^    oper-throttle:/ { sub(/:.*/, ": 0s") }
      section == "server" && /^    proxy-allowed-from:/ {
        print
        print "        - \"172.16.0.0/12\""
        print "        - \"192.168.0.0/16\""
        next
      }
      { print }
    ' \
  | awk '
      /^[[:space:]]*":6697":/ {
        print "        \":6698\":"
        print "            proxy: true"
      }
      { print }
    ' > "$CONF"

cd /ircd
/ircd-bin/ergo mkcerts || true
exec /ircd-bin/ergo run --conf "$CONF"
