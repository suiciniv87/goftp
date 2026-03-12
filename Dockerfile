FROM golang:1.21-alpine AS builder

WORKDIR /app
COPY . .
RUN go build -o ftp-server .

FROM alpine:latest
RUN apk --no-cache add ca-certificates
WORKDIR /root/
COPY --from=builder /app/ftp-server .
EXPOSE 21 21000-21010
CMD ["./ftp-server"]