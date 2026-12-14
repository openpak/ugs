# syntax=docker/dockerfile:1
# OpenPak's Unity Gaming Services backend. Plain HTTP inside the pod network —
# Traefik terminates the guest's TLS for the Unity hostnames, the same arrangement
# as servers/t17 and platforms/switch/games/klei.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/ugsd ./cmd/ugsd

FROM gcr.io/distroless/static@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
COPY --from=build /out/ugsd /ugsd
USER nonroot:nonroot
EXPOSE 22680 22681 37000/udp 37001/udp
ENTRYPOINT ["/ugsd"]
