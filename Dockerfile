FROM alpine AS depend
RUN apk add --update --no-cache ca-certificates tzdata

FROM busybox:stable-musl

LABEL org.opencontainers.image.title="nezha"
LABEL org.opencontainers.image.description="Self-hosted, lightweight server and website monitoring and O&M tool"
LABEL org.opencontainers.image.url="https://github.com/nezhahq/nezha"
LABEL org.opencontainers.image.source="https://github.com/nezhahq/nezha"
LABEL org.opencontainers.image.licenses="WTFPL"

ARG TARGETOS
ARG TARGETARCH

COPY --from=depend /etc/ssl/certs /etc/ssl/certs
COPY --from=depend /usr/share/zoneinfo /usr/share/zoneinfo
COPY ./script/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

WORKDIR /dashboard
COPY dist/dashboard-${TARGETOS}-${TARGETARCH} ./app

VOLUME ["/dashboard/data"]
EXPOSE 8008
ARG TZ=Asia/Shanghai
ENV TZ=$TZ
ENTRYPOINT ["/entrypoint.sh"]
