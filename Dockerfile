# ── build ────────────────────────────────────────────────────────────
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY . .

ARG VERSION=dev

RUN go vet ./... && go test ./...

# CGO off and a trimmed path give a static, reproducible binary.
RUN CGO_ENABLED=0 go build \
      -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/redis-lab ./cmd/server

# ── run ──────────────────────────────────────────────────────────────
# Nothing but the binary: no shell, no package manager, no CVEs to patch.
# The UI and the playground are embedded, so no other files are needed.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/redis-lab /redis-lab

EXPOSE 8080
USER nonroot:nonroot

ENTRYPOINT ["/redis-lab"]
CMD ["-listen", ":8080"]
