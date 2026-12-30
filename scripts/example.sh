#!/bin/bash
# მაგალითი: logd ამას ყოველ ალერტზე უშვებს, ერთხელ დაწყებისას და ერთხელ დასრულებისას.
#
# შენი სკრიპტი ან პროგრამა ამავე საქაღალდეში ჩადე და მიეცი უფლება:
#   chown root:logd /etc/logd/scripts/sms.sh && chmod 750 /etc/logd/scripts/sms.sh
# მერე ვებში აირჩიე: პარამეტრები, შეტყობინებები, „საკუთარი სკრიპტი“.
#
# რას მიიღებს პარამეტრებად, ვებში წერია. ამ მაგალითს სჭირდება ორი: {subject} და {message}.
# იგივე მონაცემები ცვლადებშიცაა (LOGD_STATE, LOGD_SERVER, LOGD_ERROR ...) და stdin-ზეც, JSON-ად.
# ცვლადები ყოველთვის ბრჭყალებში ჩასვი: ტექსტი ლოგიდან მოდის და მასში ყველაფერი შეიძლება ეწეროს.
#
# კოდი 0 ნიშნავს, რომ გაიგზავნა. სხვა კოდზე logd ცოტა ხანში ისევ ცდის, 24 საათამდე. ერთ გაშვებას 60 წამი აქვს.
set -euo pipefail

subject=$1 message=$2

# ფაილში ჩაწერა
printf '%s\n%s\n\n' "$(date '+%F %T') $LOGD_STATE" "$message" >>/var/lib/logd/example.log

# SMS ან სხვა სერვისი HTTP-ით (მისამართი და ველები შენი პროვაიდერის აღწერიდან):
#curl -fsS --max-time 20 --data-urlencode "to=5XXXXXXXX" --data-urlencode "text=$subject" https://sms.example.ge/send

# რასაც სკრიპტი დაწერს, ტესტის დროს ვებში ჩანს
echo "ჩაიწერა: $subject"
