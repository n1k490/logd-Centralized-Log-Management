#!/bin/bash
# logd-ის დაყენება: Rocky Linux, RHEL, AlmaLinux 8, 9 ან 10, x86_64.
#
#   ./install.sh                          ყველაფერი ერთ დისკზე
#   ./install.sh --archive-dir /archive   არქივი ცალკე დისკზე. ამის არჩევა შეიძლება, სანამ არქივი ცარიელია
#
# logd ამ სერვერზე აეწყობა, კოდი src/-შია. თუ Go არ აყენია ან ძველია, სკრიპტი go.dev-იდან გადმოწერს და დააყენებს.
# ხელახლა გაშვება პროგრამას აახლებს. პარამეტრებს, პაროლებს, მომხმარებლებსა და ლოგებს არ ეხება.
set -euo pipefail
cd "$(dirname "$0")"

say() { printf '\n\033[1m%s\033[0m\n' "$*"; }
die() { printf '\nშეჩერდა: %s\n' "$*" >&2; exit 1; }

archive=
while [ $# -gt 0 ]; do
    case $1 in
        --archive-dir) archive=${2:-}; [ -n "$archive" ] || die "--archive-dir-ს საქაღალდე სჭირდება"; shift 2 ;;
        -h | --help) sed -n '2,8s/^# \{0,1\}//p' "${0##*/}"; exit 0 ;;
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

# ---------- Go და აწყობა. თუ აქ რამე ვერ მოხერხდა, უკვე დაყენებული logd უცვლელი რჩება ----------
go_ver=1.27.5 # ამით შემოწმდა logd. უფრო ძველს, როგორც წესი, უსაფრთხოების შესწორებები აკლია, ისინი კი logd-ის შიგნით ხვდება
go_sum=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91 # go1.27.5.linux-amd64.tar.gz, გამოქვეყნებულია go.dev/dl-ზე
logd_sum=5a20383917bdba68b0c8115831ca925d1e0ee5d519e9eabe783aa2683c3ef3b9 # ამ კოდიდან ამ Go-თი ზუსტად ეს ფაილი უნდა გამოვიდეს

room() { [ "$(df -m --output=avail "$1" | tail -n 1)" -ge "$2" ] || die "$1-ში $2 MB თავისუფალი ადგილი სჭირდება"; }
room /var/tmp 250
tmp=$(mktemp -d /var/tmp/logd.XXXXXX)
unpacked=
trap 'rm -rf "${tmp:?}" ${unpacked:+"$unpacked"} /usr/local/bin/logd.new' EXIT
# runs Go without the settings of this server, so that they cannot change the result
clean() { env -i PATH=/usr/bin:/bin HOME="$tmp" TMPDIR="$tmp" GOTOOLCHAIN=local GOPROXY=off GOWORK=off "$@"; }
mkdir -p "$tmp/.config/go/telemetry"
echo off >"$tmp/.config/go/telemetry/mode" # else Go still writes here in the background while the directory is removed

# finds a Go that is new enough. The answer of Red Hat's Go is longer: go1.25.3 (Red Hat 1.25.3-1.el9_7)
find_go() {
    local g v seen=
    for g in $(PATH=$PATH:/usr/local/go/bin:/usr/local/go$go_ver/bin type -aP go); do
        g=$(readlink -f "$g")
        case $seen in *" $g "*) continue ;; esac
        seen+=" $g "
        v=$(clean "$g" env GOVERSION 2>/dev/null | sed -n 's/^go\([0-9][0-9.]*\).*/\1/p') || true
        [ -n "$v" ] || continue
        if [ "$(printf '%s\n' "$go_ver" "$v" | sort -V | head -n 1)" = "$go_ver" ]; then
            go=$g
            return
        fi
        echo "$g ძველია: $v, საჭიროა $go_ver ან ახალი"
    done
    return 1
}

if ! find_go; then
    say "Go $go_ver-ის დაყენება"
    room /usr/local 300
    file=go$go_ver.linux-amd64.tar.gz
    if [ -f "$file" ]; then
        echo "$file უკვე აქ არის"
    else
        curl -#fL --retry 2 --connect-timeout 10 -o "$tmp/$file" "https://go.dev/dl/$file" ||
            die "Go ვერ გადმოიწერა. გადმოწერე სხვა კომპიუტერზე: https://go.dev/dl/$file, ჩადე install.sh-ის გვერდით და თავიდან გაუშვი."
        file=$tmp/$file
    fi
    [ "$(sha256sum <"$file" | cut -d' ' -f1)" = "$go_sum" ] || die "${file##*/} დაზიანებულია: ჰეში go.dev-ზე გამოქვეყნებულს არ ემთხვევა"
    unpacked=$(mktemp -d /usr/local/.go.XXXXXX)
    tar -C "$unpacked" --no-same-owner -xzf "$file" || die "Go ვერ გაიშალა, მიზეზი ზემოთ წერია"
    # ადრე ამ სკრიპტის დაყენებულ Go-ს ცვლის (.logd-ით იცნობს), სხვის დაყენებულს არ ეხება
    touch "$unpacked/go/.logd"
    for old in /usr/local/go*/.logd; do
        if [ -e "$old" ]; then rm -rf "${old%/.logd}"; fi
    done
    dir=/usr/local/go
    if [ -e "$dir" ] || [ -L "$dir" ]; then dir=/usr/local/go$go_ver; fi
    mv -T "$unpacked/go" "$dir" || die "$dir უკვე არსებობს, მაგრამ იქ Go $go_ver არ მუშაობს. წაშალე და თავიდან გაუშვი."
    if command -v restorecon >/dev/null; then restorecon -R "$dir"; fi
    go=$dir/bin/go
    echo "დაყენდა: $dir"
fi

say "logd-ის აწყობა"
by=$(clean "$go" env GOVERSION)
echo "$by, $go. დაახლოებით ნახევარი წუთი სჭირდება."
(cd src && clean CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOCACHE="$tmp/cache" nice "$go" build -trimpath -buildvcs=false -ldflags '-s -w' -o "$tmp/logd" .) || die "logd ვერ აეწყო, მიზეზი ზემოთ წერია"
install -m 0755 "$tmp/logd" /usr/local/bin/logd.new # /var/tmp-იდან გაშვება ზოგ სერვერზე აკრძალულია
/usr/local/bin/logd.new version || die "აწყობილი logd არ ეშვება"
if [ "$by" = "go$go_ver" ]; then
    if [ "$(sha256sum <"$tmp/logd" | cut -d' ' -f1)" = "$logd_sum" ]; then
        echo "ზუსტად ის ფაილი გამოვიდა, რომელიც შემოწმებულია"
    else
        echo "შემოწმებული ფაილისგან განსხვავდება. თუ src/-ში კოდი შეცვალე, ეს ნორმალურია."
    fi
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
