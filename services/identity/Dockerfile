# Build from the repo root: docker build -f services/identity/Dockerfile .
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/identity ./services/identity/cmd

FROM alpine:3.20
RUN apk add --no-cache ca-certificates \
    && wget -q -O /tmp/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem \
    && cat /tmp/rds-ca.pem >> /etc/ssl/certs/ca-certificates.crt \
    && addgroup -S app && adduser -S app -G app \
    && mkdir -p /app/data/keys && chown -R app:app /app
WORKDIR /app
COPY --from=build /out/identity /app/identity
USER app
ENTRYPOINT ["/app/identity"]
