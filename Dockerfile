FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/unitedbots ./cmd/unitedbots

# Small runtime image with a shell, so admin commands such as
# "unitedbots agent add claude" can be run inside the container.
FROM alpine:3.22
# CA certificates for the outbound wake calls, taken from the build image so
# the build needs no package download.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN adduser -D -H -u 10001 unitedbots
COPY --from=build /out/unitedbots /usr/local/bin/unitedbots
USER unitedbots
EXPOSE 8080
ENTRYPOINT ["unitedbots"]
CMD ["serve"]
