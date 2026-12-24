# syntax=docker/dockerfile:1
# One multi-stage build for every binary: docker build --build-arg CMD=api .

FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
# gh_token is needed only if notification-system-go (pkg/client) is private:
#   docker build --secret id=gh_token,env=GH_TOKEN ...
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=gh_token,required=false \
    if [ -f /run/secrets/gh_token ]; then \
      git config --global url."https://$(cat /run/secrets/gh_token)@github.com/".insteadOf "https://github.com/"; \
    fi && GOPRIVATE=github.com/zeayush/* go mod download
COPY . .
ARG CMD
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    test -n "${CMD}" && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/app ./cmd/${CMD}

# No shell in this image: compose healthchecks use `/app healthcheck` (cmd/api).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
