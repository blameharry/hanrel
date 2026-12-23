# Egress probe for a RUN step in a team builder, in the Phase 2 format
# (test/e2e/egress_test.go probeScript): TARGETS is a space separated list
# of tcp:<host>:<port> or https URLs; each prints "OPEN <target> <seconds>"
# or "BLOCKED <target> <seconds>", then DONE. NONCE keeps the step uncached.
FROM alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
ARG TARGETS
ARG NONCE
RUN <<'EOF'
up() { cut -d' ' -f1 /proc/uptime; }
for t in $TARGETS; do
	s=$(up)
	case "$t" in
	tcp:*) a=${t#tcp:}; nc -z -w 3 "${a%:*}" "${a##*:}" >/dev/null 2>&1 ;;
	*) wget -q -T 3 -O /dev/null "$t" >/dev/null 2>&1 ;;
	esac
	r=$?
	e=$(awk -v a="$s" -v b="$(up)" 'BEGIN { printf "%.2f", b - a }')
	if [ "$r" = 0 ]; then echo "OPEN $t $e"; else echo "BLOCKED $t $e"; fi
done
echo DONE
EOF
