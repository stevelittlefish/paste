FROM golang:1.24-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY main.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /paste .

FROM alpine:3.22

RUN addgroup -S -g 10001 paste \
    && adduser -S -D -H -u 10001 -G paste paste \
    && mkdir -p /data \
    && chown paste:paste /data

COPY --from=build /paste /app/paste

# No config is baked in on purpose: shipping data/config.toml would publish
# this repository's default password inside the image and start a
# network-reachable server for anyone running the image without a mount.
# Provide /data/config.toml through a volume, as docker-compose.yml does.

USER paste
WORKDIR /data
EXPOSE 3948

ENTRYPOINT ["/app/paste"]
CMD ["-config", "/data/config.toml"]
