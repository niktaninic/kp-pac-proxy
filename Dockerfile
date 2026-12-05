FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /kp-pac-proxy .

FROM alpine:3.20 AS certs
RUN apk add --no-cache ca-certificates

FROM scratch
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /kp-pac-proxy /kp-pac-proxy
ENV LISTEN=0.0.0.0:8736 CACHE_DIR=/cache
EXPOSE 8736
ENTRYPOINT ["/kp-pac-proxy"]
