package daemon

import (
	"strconv"
	"strings"
	"time"
)

// The text of the shell probe: the read-only script a guest's /bin/sh runs
// (guest_probe.go says what it may do and how its reply is framed).

// probeListRunning and probeListFailed are the list-units invocations,
// shared with collectUnits so the probe asks systemd exactly what the
// collector asks.
const (
	probeListRunning = "list-units --type=service --state=running --no-legend --plain --no-pager"
	probeListFailed  = "list-units --state=failed --no-legend --plain --no-pager"
)

// probeShowProps is the `systemctl show` property list as sh words.
func probeShowProps() string {
	var b strings.Builder
	for _, p := range unitShowProps {
		b.WriteString(" -p " + p)
	}
	return b.String()
}

// GuestProbeScript is the read-only census script for one guest, shaped by
// the parts the census was narrowed to (o.Areas: a question's) and the
// asked-for facets (packages, named units, the kernel brief). The machine
// facts are always read; a part that was not asked for is not in the
// script at all. Every value that reaches it from the caller is a validated
// name (protocol.CleanPackageNames, protocol.CleanUnitNames) and is
// single-quoted all the same.
func GuestProbeScript(o CensusOpts) string {
	var b strings.Builder
	b.WriteString(probePreamble(o))
	b.WriteString(probeFactsSections())
	if o.collects("ports") {
		b.WriteString(probePortsSection())
	}
	if o.collects("units") || len(o.Units) > 0 {
		b.WriteString(probeUnitsSections(o.Units))
	}
	if o.collects("containers") {
		b.WriteString(probeContainerSections(o.Packages, o.collects("containers/os")))
	}
	if o.collects("vms") {
		b.WriteString(probeVMsSection())
	}
	if o.collects("containers") {
		b.WriteString(probeK8sSection())
	}
	if len(o.Packages) > 0 {
		b.WriteString(probePackageSections(o.Packages))
	}
	if o.Kernel {
		b.WriteString(probeKernelSection())
	}
	b.WriteString(probeHealthEnd(o))
	b.WriteString("echo '" + probeEnd + "'\n")
	return b.String()
}

// The script is assembled from the pieces below, in this order. Each piece
// is shell text that ends at a section boundary; a section is what the
// daemon parses between its "#S name" and "#E name" lines.

// probePreamble sets PATH, refuses a guest without the few tools every
// section needs, prints the header, and defines the helpers: cap bounds a
// section's lines, run captures a command's output and status, out frames
// them as a section.
func probePreamble(o CensusOpts) string {
	return `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}; export PATH
for c in awk sed grep ls cat; do
  command -v "$c" >/dev/null 2>&1 || { echo "` + probeFailed + ` no $c in this guest"; exit 3; }
done
echo '` + probeHeader + `'
` + probeHealthStart(o) + `T=
if command -v timeout >/dev/null 2>&1 && timeout 5 true >/dev/null 2>&1; then T='timeout ` + strconv.Itoa(probeCmdTimeoutS) + `'; fi
cap() { awk -v max="$1" 'NR <= max { print " " $0 } END { if (NR > max) print "#T " NR }'; }
run() { e=; o=$("$@" 2>/dev/null); r=$?; [ "$r" = 0 ] || e=$("$@" 2>&1 >/dev/null | sed -n '1,3p'); }
out() { echo "#S $1"; [ -n "$o" ] && printf '%s\n' "$o" | cap "$2"; [ -n "$e" ] && printf '%s\n' "$e" | sed 's/^/!/'; echo "#R $r"; echo "#E $1"; }

`
}

// probeFactsSections are "facts" (identity, kernel, init, package manager,
// os-release) and "passwd" (uid to name).
func probeFactsSections() string {
	return `echo '#S facts'
{
  echo "I $(id -u 2>/dev/null)"
  echo "H $(cat /proc/sys/kernel/hostname 2>/dev/null || hostname 2>/dev/null)"
  echo "M $( { cat /etc/machine-id 2>/dev/null || cat /var/lib/dbus/machine-id 2>/dev/null; } | sed -n 1p)"
  echo "K $(uname -r 2>/dev/null)"
  echo "A $(uname -m 2>/dev/null)"
  echo "C $(cat /proc/1/comm 2>/dev/null)"
  echo "L $(readlink /sbin/init 2>/dev/null)"
  for p in ` + strings.Join(quoteAll(factPaths), " ") + `; do
    if [ -d "$p" ]; then echo "D $p"; elif [ -e "$p" ] || [ -L "$p" ]; then echo "F $p"; fi
  done
  for c in dpkg-query rpm apk pacman systemctl; do command -v "$c" >/dev/null 2>&1 && echo "B $c"; done
  f=/etc/os-release; [ -r "$f" ] || f=/usr/lib/os-release
  [ -r "$f" ] && grep -E '^(ID|ID_LIKE|VERSION_ID|PRETTY_NAME)=' "$f" 2>/dev/null | sed 's/^/O /'
  true
} | cap 200
echo '#E facts'

echo '#S passwd'
awk -F: '$3 ~ /^[0-9]+$/ { print $3 " " $1 }' /etc/passwd 2>/dev/null | cap 4000
echo '#E passwd'

`
}

// probePortsSection is "ports": the listening sockets, and for each the
// process that holds it and that process's cgroup. Two ways, one reply:
//
//   - where the guest has ss (found on PATH, never assumed), one
//     `ss -Htlnupe` lists every listener with its socket uid and inode and
//     the (pid, fd) pairs that hold it. Its lines go back verbatim ("Q"), and
//     each pair is checked by reading that fd's link: only a pair whose fd
//     IS a socket becomes an "S <inode> <pid>" line, so a process name that
//     imitates ss's text can add only true facts. Only those pids' comm and
//     cgroup are read;
//   - otherwise, or when ss printed nothing usable (an iproute2 without -H,
//     no pid in it, a line that does not carry exactly one inode), the
//     listeners come from /proc/net ("N") and the holders from every
//     process's fd links ("S"), as before. "W" says that ss was there and
//     was not used.
func probePortsSection() string {
	pidsAwk := `END {
      for (p in pids) {
        c = ""; f = "/proc/" p "/comm"; if ((getline c < f) > 0) print "P " p " " c; close(f)
        f = "/proc/" p "/cgroup"; while ((getline l < f) > 0) print "G " p " " l; close(f)
      }
    }`
	return `echo '#S ports'
q=; w=
if command -v ss >/dev/null 2>&1; then
  q=$($T ss -Htlnupe 2>/dev/null) || q=
  [ -n "$q" ] && { printf '%s\n' "$q" | awk '{ n = 0; for (i = 1; i <= NF; i++) if ($i ~ /^ino:[0-9]+$/) n++; if (n != 1) bad = 1; if ($0 ~ /pid=[0-9]/) pid = 1 } END { exit !(pid && !bad) }' || q=; }
  [ -n "$q" ] || w=1
fi
if [ -n "$q" ]; then
{
  printf '%s\n' "$q" | sed 's/^/Q /; s/ *$//'
  fds=$(printf '%s\n' "$q" | awk '{ s = $0; while (match(s, /pid=[0-9]+,fd=[0-9]+/)) { t = substr(s, RSTART + 4, RLENGTH - 4); s = substr(s, RSTART + RLENGTH); n = index(t, ","); f = "/proc/" substr(t, 1, n - 1) "/fd/" substr(t, n + 4); if (!(f in seen)) { seen[f] = 1; print f } } }')
  [ -n "$fds" ] && ls -l $fds 2>/dev/null | awk '
    $(NF-1) == "->" && $NF ~ /^socket:\[[0-9]+\]$/ && $(NF-2) ~ /^\/proc\/[0-9]+\/fd\/[0-9]+$/ {
      split($(NF-2), a, "/"); pid = a[3]; s = $NF; sub(/^socket:\[/, "", s); sub(/\]$/, "", s)
      if (!((pid SUBSEP s) in seen)) { seen[pid SUBSEP s] = 1; print "S " s " " pid; pids[pid] = 1 }
    }
    ` + pidsAwk + `'
  true
} | cap 20000
else
n=$(for f in tcp tcp6 udp udp6; do
  [ -r /proc/net/$f ] || continue
  st=07; [ "${f#tcp}" != "$f" ] && st=0A
  awk -v p="$f" -v st="$st" 'NR > 1 && $4 == st { print "N " p " " $2 " " $8 " " $10 }' /proc/net/$f
done 2>/dev/null)
{
  [ -n "$w" ] && echo "W ss"
  [ -n "$n" ] && printf '%s\n' "$n"
  ino=$(printf '%s\n' "$n" | awk '$5 != 0 { printf "%s ", $5 }')
  [ -n "$ino" ] && ls -l /proc/[0-9]*/fd 2>/dev/null | awk -v want="$ino" '
    BEGIN { k = split(want, a, " "); for (i = 1; i <= k; i++) w[a[i]] = 1 }
    /^\/proc\/[0-9]+\/fd:$/ { pid = $0; sub(/^\/proc\//, "", pid); sub(/\/fd:$/, "", pid); next }
    /socket:\[[0-9]+\]$/ {
      s = $NF; sub(/^socket:\[/, "", s); sub(/\]$/, "", s)
      if (pid != "" && (s in w) && !((pid SUBSEP s) in seen)) { seen[pid SUBSEP s] = 1; print "S " s " " pid; pids[pid] = 1 }
    }
    ` + pidsAwk + `'
  true
} | cap 20000
fi
echo '#E ports'

`
}

// probeUnitsSections are the systemd sections: running and failed units of
// the system and of each logged-in user, and `systemctl show` of those plus
// the units asked for by name.
func probeUnitsSections(units []string) string {
	named := strings.Join(quoteAll(units), " ")
	// The bullet systemd prints before a failed unit on some versions is
	// U+25CF; it is matched by its octal bytes so the script stays ASCII.
	firstField := `awk '{ if ($1 == "\342\227\217" || $1 == "*") print $2; else print $1 }'`
	show := "show --no-pager" + probeShowProps() + " --"
	return `if command -v systemctl >/dev/null 2>&1; then
  run $T systemctl ` + probeListRunning + `; out units.running 4000; ur=$o
  if [ "$r" = 0 ]; then
    run $T systemctl ` + probeListFailed + `; out units.failed 2000; uf=$o
    set -f
    set -- $( { printf '%s\n' ` + named + `; printf '%s\n' "$ur" "$uf" | ` + firstField + `; } | awk 'NF && !s[$0]++' )
    set +f
    if [ $# -gt 0 ]; then run $T systemctl ` + show + ` "$@"; out units.show 30000; fi
    for uid in $(printf '%s\n' "$ur" | sed -n 's/^[^a-z]*user@\([0-9][0-9]*\)\.service .*/\1/p'); do
      un=$(awk -F: -v u="$uid" '$3 == u { print $1; exit }' /etc/passwd 2>/dev/null)
      [ -n "$un" ] || continue
      run $T systemctl --user --machine="$un@" ` + probeListRunning + `; out "units.user.running $un" 2000; a=$o
      [ "$r" = 0 ] || continue
      run $T systemctl --user --machine="$un@" ` + probeListFailed + `; out "units.user.failed $un" 2000
      set -f
      set -- $(printf '%s\n' "$a" "$o" | ` + firstField + ` | awk 'NF && !s[$0]++')
      set +f
      if [ $# -gt 0 ]; then run $T systemctl --user --machine="$un@" ` + show + ` "$@"; out "units.user.show $un" 30000; fi
    done
  fi
fi

`
}

// probeContainerSections are the container sections: which runtimes are
// there (a socket, a binary on PATH, a running process), what docker and
// podman list, rootless podman per user, and for each container its OS and
// the packages asked for, read out of its root from the outside.
func probeContainerSections(pkgs []string, images bool) string {
	return probeContainerLists() + probeContainerImages(pkgs, images)
}

// probeContainerLists is the runtimes' artifacts and what each lists.
func probeContainerLists() string {
	return `TPL=` + shellQuote(cliTemplate) + `
ITPL=` + shellQuote(inspectTemplate) + `
ids() { printf '%s\n' "$o" | awk -F '\t' '$1 ~ /^[0-9a-f]+$/ && length($1) >= 12 { printf "%s ", $1 }'; }
ds=; for s in ` + strings.Join(quoteAll(dockerSystemSockets), " ") + `; do [ -e "$s" ] && { ds=$s; break; }; done
procs=$(for f in $(grep -l -x -e dockerd -e conmon /proc/[0-9]*/comm 2>/dev/null); do
  c=$(cat "$f" 2>/dev/null); u=$(awk '/^Uid:/ { print $2; exit }' "${f%/comm}/status" 2>/dev/null)
  [ -n "$c" ] && [ -n "$u" ] && echo "proc $c $u"
done | sort -u)
dd=; printf '%s\n' "$procs" | grep -q -x 'proc dockerd 0' && dd=1
` + sockIdleShell + `di=; [ -n "$ds" ] && di=$(__si "$ds")
dirs=$(for d in ` + userRuntimeRoot + `/[0-9]*; do
  [ -d "$d" ] || continue
  if [ -e "$d/podman/podman.sock" ]; then echo "rundir ${d##*/} sock"
  elif [ -e "$d/containers" ] || [ -e "$d/libpod" ]; then echo "rundir ${d##*/} state"; fi
done)
echo '#S ctr'
{
  echo "docker.sock $ds"
  [ -n "$di" ] && echo "docker.idle $di"
  command -v docker >/dev/null 2>&1 && echo "docker.cli 1"
  [ -e /run/podman/podman.sock ] && echo "podman.sock 1"
  command -v podman >/dev/null 2>&1 && echo "podman.cli 1"
  [ -n "$procs" ] && printf '%s\n' "$procs"
  [ -n "$dirs" ] && printf '%s\n' "$dirs"
  true
} | cap 2000
echo '#E ctr'
if command -v docker >/dev/null 2>&1 && [ -z "$di" ] && { [ -n "$ds" ] || [ -n "$dd" ]; }; then
  run $T docker ps -a --format "$TPL"; out ctr.docker 20000
  i=$(ids); if [ "$r" = 0 ] && [ -n "$i" ]; then run $T docker container inspect --format "$ITPL" $i; out ctr.docker.state 20000; fi
fi
if command -v podman >/dev/null 2>&1; then
  run $T podman ps -a --format "$TPL"; out ctr.podman 20000
  i=$(ids); if [ "$r" = 0 ] && [ -n "$i" ]; then run $T podman container inspect --format "$ITPL" $i; out ctr.podman.state 20000; fi
  for uid in $( { printf '%s\n' "$procs" | awk '$2 == "conmon" { print $3 }'; printf '%s\n' "$dirs" | awk '{ print $2 }'; } | awk 'NF && $1 != 0 && !s[$1]++'); do
    un=$(awk -F: -v u="$uid" '$3 == u { print $1; exit }' /etc/passwd 2>/dev/null); [ -n "$un" ] || un=$uid
    run $T su -s /bin/sh "$un" -c "XDG_RUNTIME_DIR=` + userRuntimeRoot + `/$uid podman ps -a --format '$TPL'"; out "ctr.rootless $uid" 20000
    i=$(ids); if [ "$r" = 0 ] && [ -n "$i" ]; then
      run $T su -s /bin/sh "$un" -c "XDG_RUNTIME_DIR=` + userRuntimeRoot + `/$uid podman container inspect --format '$ITPL' $i"; out "ctr.rootless.state $uid" 20000
    fi
  done
fi

`
}

// probeContainerImages is each running container's OS and asked packages,
// read out of its root: the containers/os part.
func probeContainerImages(pkgs []string, images bool) string {
	if !images {
		return ""
	}
	return ctrShFuncs(pkgs) + `cmap=$(grep -s -H '' /proc/[0-9]*/cgroup 2>/dev/null | awk ` + shellQuote(ctrCgroupAwk) + `)
echo '#S ctr.pids'
[ -n "$cmap" ] && printf '%s\n' "$cmap" | cap 4000
echo '#E ctr.pids'
printf '%s\n' "$cmap" | while read -r cid cpid; do
  [ -n "$cid" ] || continue
  echo "#S ctr.os $cid"
  __cfacts "$cpid" 2>/dev/null | cap 4000
  echo "#E ctr.os $cid"
done

`
}

// probeVMsSection is "vms": is this guest a hypervisor itself.
func probeVMsSection() string {
	return `echo '#S vms'
{
  for s in /run/libvirt/libvirt-sock /var/run/libvirt/libvirt-sock /run/libvirt/virtqemud-sock /var/run/libvirt/virtqemud-sock; do [ -e "$s" ] && echo "sock $s"; done
  command -v virsh >/dev/null 2>&1 && echo "virsh 1"
  grep -l -E -x 'qemu-system-.*|qemu-kvm' /proc/[0-9]*/comm 2>/dev/null | sed -n '1s/.*/qemu 1/p'
  true
} | cap 20
echo '#E vms'
`
}

// probeK8sSection is "k8s": is this guest a Kubernetes node (read with the
// containers).
func probeK8sSection() string {
	return `
echo '#S k8s'
( ` + guestK8sProbe() + ` ) 2>/dev/null | cap 200
echo '#E k8s'
`
}

// probePackageSections ask each package manager the guest has about the
// named packages.
func probePackageSections(pkgs []string) string {
	names := strings.Join(quoteAll(pkgs), " ")
	return `
if command -v dpkg-query >/dev/null 2>&1; then run $T dpkg-query -W -f ` + shellQuote(dpkgQueryFormat) + ` ` + names + `; out pkg.dpkg 4000; fi
if command -v rpm >/dev/null 2>&1; then run $T rpm -q --qf ` + shellQuote(rpmQueryFormat) + ` ` + names + `; out pkg.rpm 4000; fi
for f in /lib/apk/db/installed /usr/lib/apk/db/installed; do
  [ -r "$f" ] || continue
  run awk -v want=` + shellQuote(strings.Join(pkgs, " ")) + ` 'BEGIN { k = split(want, a, " "); for (i = 1; i <= k; i++) w[a[i]] = 1 } /^P:/ { keep = (substr($0, 3) in w) } /^$/ { if (keep) print ""; keep = 0; next } keep && (/^P:/ || /^V:/)' "$f"
  out pkg.apk 4000; break
done
if command -v pacman >/dev/null 2>&1; then run $T pacman -Q ` + names + `; out pkg.pacman 4000; fi
`
}

// probeKernelSection is "kernel": the kernel-error brief since boot.
func probeKernelSection() string {
	return `
echo '#S kernel'
( ` + KernelShellScript(3, time.Time{}) + `
) 2>/dev/null | cap 600
echo '#E kernel'
`
}

// probeHealthStart takes the first CPU sample as the script starts and
// leaves a one-second timer running, so the second sample — at the end — is
// at least a second later without the script sleeping a second for nothing.
func probeHealthStart(o CensusOpts) string {
	if !o.Health {
		return ""
	}
	return `hs1=$(grep '^cpu' /proc/stat 2>/dev/null)
( sleep 1 ) >/dev/null 2>&1 &
hw=$!
`
}

// probeHealthEnd prints the /proc text health is parsed from and, for a
// guest that holds a card, its GPUs: the PCI bus from sysfs and — only when
// its binary exists — nvidia-smi's answer to the census query.
func probeHealthEnd(o CensusOpts) string {
	if !o.Health {
		return ""
	}
	s := ""
	if !o.NoGPUs {
		query := func(fields []string) string {
			return "nvidia-smi --query-gpu=" + strings.Join(fields, ",") + " --format=csv,noheader,nounits"
		}
		s += `
echo '#S gpu.pci'
for d in /sys/bus/pci/devices/*; do
  c=$(cat "$d/class" 2>/dev/null)
  [ "${c#0x03}" != "$c" ] || continue
  dr=none; [ -e "$d/driver" ] && dr=$(basename "$(readlink "$d/driver")")
  echo "${d##*/} $(cat "$d/vendor" 2>/dev/null) $(cat "$d/device" 2>/dev/null) $dr"
done | cap 200
echo '#E gpu.pci'
if command -v nvidia-smi >/dev/null 2>&1; then
  run $T ` + query(smiCensusFields) + `; out gpu.smi 200
  if [ "$r" != 0 ]; then run $T ` + query(smiCensusBasic) + `; out gpu.smi.basic 200; fi
fi
`
	}
	return s + `
wait "$hw" 2>/dev/null
echo '#S health'
{
  echo "U $(cat /proc/uptime 2>/dev/null)"
  echo "L $(cat /proc/loadavg 2>/dev/null)"
  for f in cpu memory io; do [ -r /proc/pressure/$f ] && sed -n "s/^some /P $f /p" /proc/pressure/$f; done
  grep -E '^(MemTotal|MemAvailable|SwapTotal|SwapFree):' /proc/meminfo 2>/dev/null | sed 's/^/M /'
  [ -n "$hs1" ] && printf '%s\n' "$hs1" | sed 's/^/1 /'
  grep '^cpu' /proc/stat 2>/dev/null | sed 's/^/2 /'
  true
} | cap 4000
echo '#E health'
`
}
