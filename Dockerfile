# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/RPCU/volsync-ui/cmd.Version=${VERSION} -X github.com/RPCU/volsync-ui/cmd.Commit=${COMMIT}" \
      -o /out/volsync-ui .

# restic does the work on the repositories. Keep its version close to the one
# in VolSync's mover image.
FROM restic/restic:0.20.0
COPY --from=build /out/volsync-ui /volsync-ui
ENV HOME=/tmp
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/volsync-ui"]
# OpenChoreo cannot set command/args: the default must start the server.
CMD ["serve"]
