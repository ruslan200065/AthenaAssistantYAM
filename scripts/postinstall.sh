#!/bin/sh
# Install only Athena's files. Luna owns plugin registration and service state.
set -eu

LIVE=/data/quazar/luna/data/plugins/athena.assistant
SRC="$YAM_PKG/share/athena.assistant"
files='bin/negatives.bin bin/athena plugin.toml'
if [ -f "$SRC/bin/trainer.wasm.gz" ] || [ -f "$SRC/bin/wasm_exec.js" ]; then
    files="$files bin/trainer.wasm.gz bin/wasm_exec.js"
fi

for file in $files; do
    if [ ! -f "$SRC/$file" ]; then
        echo "athena: missing package file $file" >&2
        exit 1
    fi
done

mkdir -p "$LIVE/bin"
LOCK="$LIVE/.install-lock"
if ! mkdir "$LOCK"; then
    echo "athena: cannot acquire installation lock" >&2
    exit 1
fi

committed=false
changed=''
cleanup() {
    status=$?
    trap - 0 HUP INT TERM
    rollback_failed=false
    if [ "$committed" != true ]; then
        for file in $changed; do
            if [ -f "$LOCK/new/$file" ]; then
                continue
            fi
            if [ -f "$LOCK/old/$file" ]; then
                mv -f "$LOCK/old/$file" "$LIVE/$file" || rollback_failed=true
            else
                rm -f "$LIVE/$file" || rollback_failed=true
            fi
        done
    fi
    if [ "$rollback_failed" = true ]; then
        echo "athena: rollback incomplete; backups kept at $LOCK/old" >&2
        exit 1
    fi
    for file in $files; do
        rm -f "$LOCK/new/$file" "$LOCK/old/$file"
    done
    rmdir "$LOCK/new/bin" "$LOCK/old/bin" "$LOCK/new" "$LOCK/old" "$LOCK" 2>/dev/null || true
    exit "$status"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

mkdir -p "$LOCK/new/bin" "$LOCK/old/bin"
for file in $files; do
    if [ -f "$LIVE/$file" ] && cmp -s "$SRC/$file" "$LIVE/$file"; then
        if [ "$file" != bin/athena ] || [ -x "$LIVE/$file" ]; then
            continue
        fi
    fi
    case "$file" in
        bin/athena) mode=755; permissions=-rwxr-xr-x ;;
        *) mode=644; permissions=-rw-r--r-- ;;
    esac
    # Package and live files are normally on the same filesystem. Avoid a
    # second copy if the immutable package file already has the right mode.
    src_info=$(LC_ALL=C ls -ld "$SRC/$file" 2>/dev/null || true)
    linked=false
    case "$src_info" in
        "$permissions "*) if ln "$SRC/$file" "$LOCK/new/$file" 2>/dev/null; then linked=true; fi ;;
    esac
    if [ "$linked" != true ]; then
        cp "$SRC/$file" "$LOCK/new/$file"
        chmod "$mode" "$LOCK/new/$file"
    fi
    if [ -f "$LIVE/$file" ]; then
        ln "$LIVE/$file" "$LOCK/old/$file"
    fi
done

# All copies and disk allocation are complete before replacing any live file.
for file in $files; do
    if [ -f "$LOCK/new/$file" ]; then
        changed="$file $changed"
        mv -f "$LOCK/new/$file" "$LIVE/$file"
    fi
done
committed=true

echo "athena: plugin installed at $LIVE"
echo "athena: use Luna's plugin rescan and service/enable endpoints to activate"
