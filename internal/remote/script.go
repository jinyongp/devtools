package remote

import (
	"bytes"
	"compress/gzip"
	"strings"
)

// Home is the directory of everything that devtools keeps on a host, below the
// home directory of the user there. It has no spaces on any system, because
// build tools run inside it. An installed devtools does not use it.
const Home = ".local/share/devtools-remote"

// The script runs before devtools is there. It only uses what every system
// with a POSIX shell has. The user's own shell reads the text first, so it is
// one line without single quotes, exclamation marks or doubled backslashes.
var script = strings.Join([]string{
	`set -f`,
	`m=$1 i=$2 v=$3 p=$4 n=$5`,
	`o=$(uname -s) a=$(uname -m) w=`,
	// Git for Windows has a POSIX shell, too. Its programs are for x64, also on a
	// computer with an ARM64 processor.
	`case $o in *-ARM64) a=arm64 ;; esac`,
	`case $o in *_NT-*) o=Windows w=.exe ;; esac`,
	`echo`,
	`echo "$m $o $a"`,
	`umask 077`,
	`d=$HOME/` + Home + `/bin/$i-$o-$a f=$d/devtools$w`,
	`go() { echo ready; exec "$f" __remote serve "$p"; }`,
	`if [ -z "$n" ] && [ -x "$f" ]; then go; fi`,
	`no() { echo "$@"; exit 1; }`,
	`e=$(mkdir -p "$d" 2>&1) || no error $e`,
	`t=$(mktemp "$d/new.XXXXXX$w" 2>&1) || no error $t`,
	`clean() { rm -f "$t"; }`,
	`trap clean EXIT`,
	`trap "exit 1" HUP INT TERM`,
	`if command -v gzip >/dev/null 2>&1; then z=gzip; else z=plain; fi`,
	`echo "send $z"`,
	`read -r s h || exit 1`,
	`if [ $z = gzip ]; then e=$({ head -c "$s" | gzip -dc >"$t"; } 2>&1); else e=$({ head -c "$s" >"$t"; } 2>&1); fi`,
	`[ -z "$e" ] || no error $e`,
	`c=$(sha256sum <"$t" 2>/dev/null || shasum -a 256 <"$t" 2>/dev/null)`,
	`[ "$c" ] || no error sha256sum and shasum are missing`,
	`[ "${c%% *}" = "$h" ] || no damaged`,
	`e=$(chmod 700 "$t" 2>&1) || no error $e`,
	`e=$("$t" __remote check "$v" 2>&1 </dev/null)`,
	`r=$?`,
	`[ $r = 0 ] || no blocked $r $e`,
	`e=$(mv -f "$t" "$f" 2>&1) || no error $e`,
	`go`,
}, "; ")

// startCommand is the command line for the user's shell on the host.
func startCommand(mark, identity string, b Build, resend bool) string {
	again := ""
	if resend {
		again = "again"
	}
	return "exec sh -c '" + script + "' sh " + strings.Join([]string{mark, identity, b.stamp(), b.Sender, again}, " ")
}

// pack compresses an executable for the script.
func pack(image []byte) []byte {
	var packed bytes.Buffer
	// The time counts more than the last few percent.
	writer, _ := gzip.NewWriterLevel(&packed, gzip.BestSpeed)
	// A buffer accepts every write.
	_, _ = writer.Write(image)
	_ = writer.Close()
	return packed.Bytes()
}
