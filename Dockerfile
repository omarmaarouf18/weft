# One image recipe for every service in the workspace:
#   docker build --build-arg PKG=services/auth -t auth .
FROM golang:1.26.12 AS build
WORKDIR /src
COPY . .
ARG PKG
RUN test -n "$PKG" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./${PKG}

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE 8080 9090
ENTRYPOINT ["/app"]
