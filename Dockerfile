# Digest-pinned multi-arch index (amd64 + arm64); Dependabot bumps it.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

ARG TARGETARCH

COPY zpinit-linux-${TARGETARCH} /usr/local/bin/zpinit
COPY zpctl-linux-${TARGETARCH} /usr/local/bin/zpctl

# bash and curl are playground conveniences (`docker exec -it zp bash`,
# `curl http://localhost` from inside a service). They cost ~3 MB; pull
# them only if you're using the image directly. If you only need the
# binaries (`COPY --from=ghcr.io/0ploy/zpinit /usr/local/bin/zpinit …`)
# you never pay for them — the COPY --from sees just the two binaries.
#
# The last line gives the playground shell Tab completion for zpctl:
# Alpine's bash sources every /etc/bash/*.sh from interactive shells.
RUN apk add --no-cache bash curl \
 && chmod +x /usr/local/bin/zpinit /usr/local/bin/zpctl \
 && zpctl completion bash > /etc/bash/zpctl-completion.sh

# Doubles as a binary-delivery layer (`COPY --from=ghcr.io/0ploy/zpinit`)
# and a playground image: `docker run -it ghcr.io/0ploy/zpinit` starts
# zpinit as PID 1 with zero services so you can `docker exec` in,
# install software, drop service files into /etc/zpinit/services/,
# and `zpctl reread` to bring them up.
ENTRYPOINT ["zpinit"]
