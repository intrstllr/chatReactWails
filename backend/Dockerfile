FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /tracker ./cmd/server

FROM alpine:3.22
RUN adduser -D -H -u 10001 tracker
COPY --from=builder /tracker /tracker
USER tracker
EXPOSE 8080
ENTRYPOINT ["/tracker"]
