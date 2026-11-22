# agentd in a container. Mostly useful for trying the API: agentd follows sessions through ~/.claude, ~/.pi,
# /proc and tmux of the host, so a real deployment runs the binary directly (see README). If you do run it here,
# mount the host's home read-write and share the PID namespace (--pid=host), and pass the token via BRIDGE_TOKEN.
FROM scratch
ARG TARGETARCH
COPY dist/agentd-linux-${TARGETARCH} /agentd
USER 65532:65532
EXPOSE 3456
ENTRYPOINT ["/agentd"]
CMD ["serve", "--lan"]
