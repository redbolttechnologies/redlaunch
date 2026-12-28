#!/usr/bin/env bash
# Installs Redlaunch Native on a server without Docker. Run as root.
# Set REDLAUNCH_NATIVE_VERSION=vX.Y.Z to install a specific release.

set -Eeuo pipefail
umask 077
export LC_ALL=C

readonly release_url='https://github.com/redbolttechnologies/redlaunch/releases'
readonly binary_dir='/opt/redlaunch-native/bin'
readonly panel_unit='redlaunch-native.service'
work_dir=

fail() {
	printf 'install: %s\n' "$*" >&2
	exit 1
}

cleanup() {
	if [[ -n $work_dir ]]; then
		rm -rf -- "$work_dir"
	fi
}

download() {
	curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
		--retry 3 --output "$2" -- "$1" || fail "could not download $1"
}

# The script itself may arrive on standard input, so questions use the terminal.
ask() {
	local value
	printf '%s' "$1" >&3
	IFS= read -r value <&3 || fail 'input interrupted'
	printf '%s' "$value"
}

ask_secret() {
	local value
	printf '%s' "$1" >&3
	IFS= read -r -s value <&3 || fail 'input interrupted'
	printf '\n' >&3
	printf '%s' "$value"
}

create_first_user() {
	local program=$1 email password confirmation

	printf 'Create the first user of the panel.\n' >&3
	while true; do
		email=$(ask 'Email address: ')
		password=$(ask_secret 'Password (8-128 characters): ')
		confirmation=$(ask_secret 'Confirm password: ')
		if [[ $password != "$confirmation" ]]; then
			printf 'The passwords do not match. Try again.\n' >&3
			continue
		fi
		# The program validates both values and explains what is wrong.
		if printf '%s\n' "$password" | "$program" user-create --email "$email" --password-stdin; then
			return
		fi
		printf 'Try again.\n' >&3
	done
}

main() {
	local arch base asset expected program has_users

	[[ $EUID -eq 0 ]] || fail 'run this script as root, for example with sudo'
	[[ $(uname -s) == Linux ]] || fail 'this script supports Linux only'
	case $(uname -m) in
		x86_64) arch=amd64 ;;
		aarch64) arch=arm64 ;;
		*) fail "unsupported architecture: $(uname -m)" ;;
	esac
	command -v curl >/dev/null 2>&1 || fail 'curl is required; install it with: apt-get install curl'
	[[ ! -e /etc/systemd/system/$panel_unit ]] ||
		fail 'Redlaunch Native is already installed; update it from its Settings page'

	base="$release_url/latest/download"
	if [[ -n ${REDLAUNCH_NATIVE_VERSION:-} ]]; then
		[[ $REDLAUNCH_NATIVE_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
			fail 'REDLAUNCH_NATIVE_VERSION must look like v1.2.3'
		base="$release_url/download/$REDLAUNCH_NATIVE_VERSION"
	fi

	[[ -d /opt ]] || install -d -m 755 /opt
	work_dir=$(mktemp -d /opt/.redlaunch-native.XXXXXX)
	trap cleanup EXIT
	asset="redlaunch-native-linux-$arch"
	program="$work_dir/$asset"

	printf 'Downloading Redlaunch Native...\n'
	download "$base/$asset" "$program"
	download "$base/SHA256SUMS" "$work_dir/SHA256SUMS"
	expected=$(awk -v name="$asset" '$2 == name { print $1 }' "$work_dir/SHA256SUMS")
	[[ $expected =~ ^[0-9a-f]{64}$ ]] || fail 'the release has no checksum for this program'
	printf '%s  %s\n' "$expected" "$program" | sha256sum --check --status ||
		fail 'the downloaded program does not match its checksum'
	chmod 755 "$program"

	printf 'Checking the server...\n'
	"$program" check-server || fail 'the server does not meet the requirements; nothing was installed'

	has_users=$("$program" has-users)
	if [[ $has_users != yes ]]; then
		( : <>/dev/tty ) 2>/dev/null || fail 'run this script in a terminal; it asks for the first user'
		exec 3<>/dev/tty
		create_first_user "$program"
		exec 3<&-
	fi

	install -d -m 755 /opt/redlaunch-native "$binary_dir"
	mv -f -- "$program" "$binary_dir/redlaunch-native"
	ln -sfn "$binary_dir/redlaunch-native" /usr/local/bin/redlaunch-native
	"$binary_dir/redlaunch-native" write-units
	systemctl start "$panel_unit" ||
		fail "the panel did not start; see: journalctl -u $panel_unit"

	cat <<EOF

Redlaunch Native is running. It listens on this server only, so connect
through an SSH tunnel from your computer:

  ssh -L 8080:127.0.0.1:8080 root@SERVER_ADDRESS

Then open http://localhost:8080 to install Caddy and set the panel's domain.
EOF
}

main "$@"
