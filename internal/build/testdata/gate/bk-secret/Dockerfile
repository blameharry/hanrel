# Step sandbox probe for a team builder: a secret mount reaches the step
# (build.go passes --secret), BuildKit's own seccomp profile applies to the
# step, and the step's user namespace map. NONCE keeps the step uncached.
FROM alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
ARG NONCE
RUN --mount=type=secret,id=K,env=K <<'EOF'
echo "secret-len ${#K}"
grep Seccomp: /proc/self/status
echo uid_map
cat /proc/self/uid_map
echo end_uid_map
EOF
