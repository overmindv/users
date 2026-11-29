#!/bin/sh
# Jet очищает выходной каталог: сначала генерируем и проверяем соседнюю копию.
set -eu
parent=internal/adapter/postgres
target=$parent/generated
mkdir -p "$parent"
work=$(mktemp -d "$parent/.jet.XXXXXXXX")
locked=false
cleanup() {
    if test -d "$work/old" && ! test -e "$target"; then mv "$work/old" "$target"; fi
    if "$locked"; then rmdir "$parent/.jet-install"; fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
mkdir "$work/new"
go run ./internal/cmd/jetgen "$work/new"

# Защита от подключения к пустой или частично мигрированной базе.
for name in users user_security_guard user_security_audit user_sessions user_refresh_families \
    user_refresh_tokens user_recovery_tokens recovery_mail_outbox user_outbox_events \
    topic_review_grants login_throttle_buckets privacy_requests privacy_owner_steps \
    privacy_export_pages privacy_deletion_counter privacy_deletion_ledger; do
    for package in model table; do
        test -s "$work/new/$package/$name.go" || {
            echo "Missing generated $package/$name.go; check Users migrations." >&2
            exit 1
        }
    done
done

case "$1" in
    check) diff -ru "$target" "$work/new" ;;
    generate)
        mkdir "$parent/.jet-install" || { echo 'Jet installation already in progress' >&2; exit 1; }
        locked=true
        if test -e "$target"; then mv "$target" "$work/old"; fi
        mv "$work/new" "$target" ;;
    *) exit 2 ;;
esac
