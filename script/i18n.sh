#!/bin/bash
set -euo pipefail

if [[ $PWD != "$(git rev-parse --show-toplevel)" ]]; then
	echo "Must execute in the project root" >&2
	exit 1
fi

TEMPLATE="pkg/i18n/template.pot"
TRANSLATIONS="pkg/i18n/translations"

check_catalogs() (
	local work_dir dir po_file mo_file
	work_dir=$(mktemp -d)
	trap 'rm -rf "$work_dir"' EXIT
	for dir in "$TRANSLATIONS"/*; do
		po_file="$dir/LC_MESSAGES/nezha.po"
		mo_file=${po_file%.po}.mo
		msgcmp --use-fuzzy --use-untranslated --no-fuzzy-matching "$po_file" "$TEMPLATE"
		# Check Weblate suggestions for format errors, but never ship fuzzy text.
		msgfmt --check --use-fuzzy "$po_file" -o /dev/null
		msgfmt "$po_file" -o "$work_dir/nezha.mo"
		# Compare decoded messages, not the compiler's binary layout or hash table.
		msgunfmt --sort-output "$mo_file" -o "$work_dir/embedded.po"
		msgunfmt --sort-output "$work_dir/nezha.mo" -o "$work_dir/compiled.po"
		if ! diff -u "$work_dir/embedded.po" "$work_dir/compiled.po"; then
			echo "$mo_file is stale; run script/i18n.sh compile" >&2
			exit 1
		fi
	done
)

process_catalogs() {
	local command=$1 locale=$2 dir po_file
	local matched=false
	for dir in "$TRANSLATIONS"/*; do
		[[ -d "$dir" ]] || continue
		[[ -z "$locale" || ${dir##*/} == "$locale" ]] || continue
		matched=true
		po_file="$dir/LC_MESSAGES/nezha.po"
		case "$command" in
		compile) msgfmt --check "$po_file" -o "${po_file%.po}.mo" ;;
		# Similar messages may have different meanings and format arguments.
		update) msgmerge --no-fuzzy-matching -U "$po_file" "$TEMPLATE" ;;
		esac
	done
	if [[ $matched == false ]]; then
		echo "No matching locale: $locale" >&2
		return 1
	fi
}

case "${1:-}" in
check)
	check_catalogs
	;;
compile|update)
	process_catalogs "$1" "${2:-}"
	;;
generate)
	case "${2:-}" in
	template)
		mapfile -t src < <(find . -name '*.go' | sort)
		xgettext -C --add-comments=TRANSLATORS: -kErrorT -kT -kTf -kN:1,2 --from-code=UTF-8 -o "$TEMPLATE" "${src[@]}"
		;;
	en)
		msginit --input="$TEMPLATE" --locale=en_US.UTF-8 --output-file="$TRANSLATIONS/en_US/LC_MESSAGES/nezha.po" --no-translator
		process_catalogs compile en_US
		;;
	*) echo "Usage: $0 generate {template|en}" >&2; exit 1 ;;
	esac
	;;
*)
	echo "Usage: $0 {check|compile [locale]|update [locale]|generate {template|en}}" >&2
	exit 1
	;;
esac
