# One image recipe for every service in the workspace:
#   docker build --build-arg PKG=services/auth -t auth .
# A service that does not use gRPC builds smaller (about 13 MiB) with GOTAGS=nogrpc:
#   docker build --build-arg PKG=services/auth --build-arg GOTAGS=nogrpc -t auth .
FROM golang:1.26.12 AS build
WORKDIR /src
COPY . .
ARG PKG
ARG GOTAGS=""
RUN test -n "$PKG" && CGO_ENABLED=0 go build -trimpath -tags "$GOTAGS" -ldflags="-s -w" -o /out/app ./${PKG}

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE 8080 9090
ENTRYPOINT ["/app"]
