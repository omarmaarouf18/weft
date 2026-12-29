module github.com/omarmaarouf18/weft/services

go 1.26.0

toolchain go1.26.12

require (
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/omarmaarouf18/weft/drivers/grpc v0.0.0
	github.com/omarmaarouf18/weft/drivers/mongo v0.0.0
	github.com/omarmaarouf18/weft/drivers/otlp v0.0.0
	github.com/omarmaarouf18/weft/drivers/redis v0.0.0
	github.com/omarmaarouf18/weft/kit v1.0.0-rc.1
	go.mongodb.org/mongo-driver/v2 v2.11.0
	google.golang.org/grpc v1.86.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/compress v1.21.0 // indirect
	github.com/redis/go-redis/v9 v9.24.1 // indirect
	github.com/sony/gobreaker/v2 v2.4.0 // indirect
	github.com/xdg-go/scram v1.4.1 // indirect
	github.com/xdg-go/stringprep v1.0.5 // indirect
	github.com/youmark/pkcs8 v0.0.0-20240726163527-a2c0da244d78 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.73.0 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261214173527-5f09e1c32006 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/omarmaarouf18/weft/kit => ../kit

replace github.com/omarmaarouf18/weft/drivers/mongo => ../drivers/mongo

replace github.com/omarmaarouf18/weft/drivers/redis => ../drivers/redis

replace github.com/omarmaarouf18/weft/drivers/grpc => ../drivers/grpc

replace github.com/omarmaarouf18/weft/drivers/otlp => ../drivers/otlp
