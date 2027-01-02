FROM golang:1.27-alpine AS build

WORKDIR /go/apps/iotex-core

RUN apk add --no-cache make gcc build-base musl-dev linux-headers git ca-certificates libstdc++

COPY go.mod .
COPY go.sum .

RUN go mod download

COPY . .
ARG PACKAGE_VERSION
ARG PACKAGE_COMMIT_ID
ARG GIT_STATUS
ENV CGO_CFLAGS=-D_LARGEFILE64_SOURCE
RUN mkdir -p $GOPATH/pkg/linux_amd64/github.com/iotexproject/ && \
    PACKAGE_VERSION=$PACKAGE_VERSION PACKAGE_COMMIT_ID=$PACKAGE_COMMIT_ID GIT_STATUS=$GIT_STATUS \
    make clean build build-actioninjector build-addrgen

FROM alpine:3.21

RUN apk add --no-cache --no-scripts libstdc++ logrotate

RUN mkdir -p /etc/iotex/
COPY --from=build /go/apps/iotex-core/bin/server /usr/local/bin/iotex-server
COPY --from=build /go/apps/iotex-core/bin/actioninjectorv2 /usr/local/bin/iotex-actioninjectorv2
COPY --from=build /go/apps/iotex-core/bin/addrgen /usr/local/bin/iotex-addrgen
COPY --from=build /go/apps/iotex-core/bin/ioctl /usr/local/bin/ioctl

RUN mkdir -p /var/lib/
RUN touch /var/lib/logrotate.status
COPY logrotate.conf /etc/logrotate.d/iotex
RUN echo -e "#!/bin/sh\n\n/usr/sbin/logrotate -f /etc/logrotate.d/iotex" > /etc/periodic/daily/logrotate

COPY entrypoint.sh /usr/local/bin
RUN chmod +x /usr/local/bin/entrypoint.sh
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["iotex-server"]
