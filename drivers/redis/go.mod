module github.com/omarmaarouf18/weft/drivers/redis

go 1.26.0

toolchain go1.26.12

require (
	github.com/alicebob/miniredis/v2 v2.41.0
	github.com/omarmaarouf18/weft/kit v1.0.0-rc.1
	github.com/redis/go-redis/v9 v9.24.1
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	github.com/sony/gobreaker/v2 v2.4.0 // indirect
	github.com/yuin/gopher-lua v1.1.2 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace github.com/omarmaarouf18/weft/kit => ../../kit
