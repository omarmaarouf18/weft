# One image recipe for every service in the workspace:
#   docker build --build-arg PKG=services/auth -t auth .
# GOTAGS passes build tags through, if a service defines any. gRPC is no longer a tag: a
# service links it only when it uses drivers/grpc.
FROM golang:1.26.12 AS build
WORKDIR /src
COPY . .
ARG PKG
ARG GOTAGS=""
RUN test -n "$PKG" && CGO_ENABLED=0 go build -trimpath -tags "$GOTAGS" -ldflags="-s -w" -o /out/app ./${PKG}

# Pinned by digest: the tag moves. Dependabot (docker) proposes the new one.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE 8080 9090
ENTRYPOINT ["/app"]
