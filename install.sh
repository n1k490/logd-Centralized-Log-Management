#!/bin/bash
# logd-ის დაყენება: Rocky Linux, RHEL, AlmaLinux 8, 9 ან 10, x86_64.
#
#   ./install.sh                          ყველაფერი ერთ დისკზე
#   ./install.sh --archive-dir /archive   არქივი ცალკე დისკზე. ამის არჩევა შეიძლება, სანამ არქივი ცარიელია
#
# ხელახლა გაშვება პროგრამას აახლებს. პარამეტრებს, პაროლებს, მომხმარებლებსა და ლოგებს არ ეხება.
set -euo pipefail
cd "$(dirname "$0")"

say() { printf '\n\033[1m%s\033[0m\n' "$*"; }
die() { printf '\nშეჩერდა: %s\n' "$*" >&2; exit 1; }

archive=
while [ $# -gt 0 ]; do
    case $1 in
        --archive-dir) archive=${2:-}; [ -n "$archive" ] || die "--archive-dir-ს საქაღალდე სჭირდება"; shift 2 ;;
        -h | --help) sed -n '2,7s/^# \{0,1\}//p' "$0"; exit 0 ;;
        *) die "უცნობი პარამეტრი: $1" ;;
    esac
done

[ "$(id -u)" = 0 ] || die "გაუშვი root-ით"
[ "$(uname -m)" = x86_64 ] || die "მხოლოდ x86_64-ისთვისაა"
grep -qw avx2 /proc/cpuinfo || die "პროცესორში AVX2 არ ჩანს, ClickHouse-ს კი სჭირდება. ვირტუალურ მანქანაში CPU-ს ტიპად host მიუთითე."
if [ -n "$archive" ]; then
    case $archive in /*) ;; *) die "--archive-dir სრული გზა უნდა იყოს, მაგალითად /archive" ;; esac
    [ -d "$archive" ] || die "$archive არ არსებობს. ჯერ დისკი მიამაგრე."
    archive=${archive%/}
fi

if ! rpm -q clickhouse-server >/dev/null 2>&1; then
    say "ClickHouse-ის დაყენება (LTS)"
    dnf install -y dnf-plugins-core
    dnf config-manager --add-repo https://packages.clickhouse.com/rpm/clickhouse.repo
    dnf config-manager --set-disabled clickhouse-stable
    dnf config-manager --set-enabled clickhouse-lts
    dnf install -y clickhouse-server clickhouse-client
fi
echo "ClickHouse: $(rpm -q --qf '%{VERSION}' clickhouse-server)"

say "მომხმარებელი და პაროლები"
getent group logd >/dev/null || groupadd --system logd
getent passwd logd >/dev/null || useradd --system --gid logd --home-dir /var/lib/logd --no-create-home --shell /sbin/nologin logd
install -d -o root -g logd -m 0750 /etc/logd
install -d -o logd -g logd -m 0750 /var/lib/logd
if [ ! -d /etc/logd/scripts ]; then # შეტყობინებების საკუთარი სკრიპტები. მათი შეცვლა მხოლოდ root-ს შეუძლია
    install -d -o root -g logd -m 0750 /etc/logd/scripts
    install -o root -g logd -m 0750 scripts/example.sh /etc/logd/scripts/example.sh
fi
secret() { head -c 33 /dev/urandom | base64 -w0 | tr '+/' '-_'; }
hash() { printf %s "$1" | sha256sum | cut -d' ' -f1; }
if [ ! -s /etc/logd/clickhouse.pass ]; then
    (umask 077; secret >/etc/logd/clickhouse.pass)
    chown root:logd /etc/logd/clickhouse.pass
    chmod 0640 /etc/logd/clickhouse.pass
fi

say "ClickHouse-ის პარამეტრები"
ch=/etc/clickhouse-server
put() {
    local new
    new=$(mktemp)
    cat >"$new"
    if [ -e "$ch/$1" ] && ! cmp -s "$new" "$ch/$1"; then cp -p "$ch/$1" "$ch/$1.old"; fi
    install -o clickhouse -g clickhouse -m 0400 "$new" "$ch/$1"
    rm -f "$new"
}
put config.d/logd.xml <etc/clickhouse-config.xml
sed "s/@HASH@/$(hash "$(cat /etc/logd/clickhouse.pass)")/" etc/clickhouse-users.xml | put users.d/logd.xml
if [ -n "$archive" ]; then
    install -d -o clickhouse -g clickhouse -m 0750 "$archive/clickhouse"
    sed "s|@DIR@|$archive|" etc/clickhouse-archive.xml | put config.d/logd-archive.xml
fi
systemctl enable clickhouse-server
systemctl restart clickhouse-server
for _ in $(seq 60); do
    curl -fsS -o /dev/null http://127.0.0.1:8123/ping 2>/dev/null && break
    sleep 1
done
curl -fsS -o /dev/null http://127.0.0.1:8123/ping || die "ClickHouse არ გაეშვა. ნახე: journalctl -u clickhouse-server და /var/log/clickhouse-server/clickhouse-server.err.log"
# The package leaves the user "default" without a password. Then every program on this server could read all logs.
if clickhouse-client --user default --password '' --query 'SELECT 1' >/dev/null 2>&1; then
    p=$(secret)
    put users.d/logd-default.xml <<XML
<!-- logd: the password for clickhouse-client is in /root/.clickhouse-client/config.xml -->
<clickhouse><users><default><password remove="1"/><password_sha256_hex>$(hash "$p")</password_sha256_hex></default></users></clickhouse>
XML
    install -d -m 0700 /root/.clickhouse-client
    (umask 077; printf '<config><user>default</user><password>%s</password></config>\n' "$p" >/root/.clickhouse-client/config.xml)
fi

# asks the database as the user logd; the password does not appear in the list of processes
query() {
    printf 'header = "X-ClickHouse-User: logd"\nheader = "X-ClickHouse-Key: %s"\n' "$(cat /etc/logd/clickhouse.pass)" |
        curl -fsS -K - --data-binary "$1" http://127.0.0.1:8123/ || die "ბაზამ ვერ უპასუხა: $1"
}
[ -e /etc/logd/logd.conf ] || install -o root -g logd -m 0640 etc/logd.conf /etc/logd/logd.conf
if [ -n "$archive" ] && ! grep -q '^archive_storage' /etc/logd/logd.conf; then
    exists=$(query "SELECT count() FROM system.tables WHERE database = 'logd' AND name = 'logs_archive'")
    if [ "$exists" != 0 ]; then
        rows=$(query "SELECT count() FROM logd.logs_archive")
        [ "$rows" = 0 ] || die "არქივში უკვე $rows ჩანაწერი დევს. მისი სხვა დისკზე გადატანა ამ სკრიპტს არ შეუძლია."
        query "DROP TABLE logd.logs_archive SYNC"
        query "DROP TABLE IF EXISTS logd.logs_moving SYNC"
    fi
    printf '\n# არქივი ცალკე დისკზეა: %s\narchive_storage = archive\n' "$archive" >>/etc/logd/logd.conf
fi

say "logd"
install -d /etc/sysctl.d
printf '# logd: room for bursts of UDP syslog\nnet.core.rmem_max = 67108864\n' >/etc/sysctl.d/90-logd.conf
sysctl -q -p /etc/sysctl.d/90-logd.conf || echo "net.core.rmem_max ვერ შეიცვალა"
install -m 0755 logd /usr/local/bin/logd.new
mv -f /usr/local/bin/logd.new /usr/local/bin/logd
install -m 0644 etc/logd.service /etc/systemd/system/logd.service
if command -v restorecon >/dev/null; then restorecon -R /usr/local/bin/logd /etc/systemd/system/logd.service /etc/logd /var/lib/logd ${archive:+"$archive/clickhouse"}; fi
systemctl daemon-reload
for i in 1 2 3 4 5; do # the new passwords need a moment
    runuser -u logd -- /usr/local/bin/logd check && break
    [ $i -lt 5 ] || die "logd ბაზას ვერ უკავშირდება"
    sleep 2
done

if [ ! -s /var/lib/logd/state.json ]; then
    say "პირველი მომხმარებელი, ადმინისტრატორი"
    while :; do
        read -rp "სახელი (ლათინურად): " name
        /usr/local/bin/logd passwd "$name" admin && break
    done
fi
systemctl enable logd
systemctl restart logd || { journalctl -u logd -n 20 --no-pager; die "logd არ გაეშვა"; }

say "მზადაა"
/usr/local/bin/logd version
ip=$(hostname -I 2>/dev/null | awk '{print $1}') || true
echo "ვები: https://${ip:-სერვერის-IP}:8443"
journalctl -u logd -n 20 --no-pager 2>/dev/null | grep -o 'SHA-256 fingerprint.*' | tail -1 || true
echo "firewall-ში გასახსნელია 514 TCP და UDP (სერვერებისთვის) და 8443 TCP (შენთვის). ბრძანებები README.md-შია."
