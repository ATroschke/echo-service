FROM golang:1.23-alpine AS builder
WORKDIR /app
COPY . .
RUN go mod tidy && CGO_ENABLED=0 go build -o /echo-service .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=builder /echo-service /echo-service
EXPOSE 8080
ENTRYPOINT ["/echo-service"]
