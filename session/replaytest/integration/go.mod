module trpc.group/trpc-go/trpc-agent-go/session/replaytest/integration

go 1.23.0

require (
	trpc.group/trpc-go/trpc-agent-go v1.12.0
	trpc.group/trpc-go/trpc-agent-go/memory/mysql v1.12.0
	trpc.group/trpc-go/trpc-agent-go/memory/postgres v1.12.0
	trpc.group/trpc-go/trpc-agent-go/memory/redis v1.12.0
	trpc.group/trpc-go/trpc-agent-go/session/clickhouse v1.12.0
	trpc.group/trpc-go/trpc-agent-go/session/mysql v1.12.0
	trpc.group/trpc-go/trpc-agent-go/session/postgres v1.12.0
	trpc.group/trpc-go/trpc-agent-go/session/redis v1.12.0
)

require (
	filippo.io/edwards25519 v1.1.1 // indirect
	github.com/ClickHouse/ch-go v0.65.1 // indirect
	github.com/ClickHouse/clickhouse-go/v2 v2.34.0 // indirect
	github.com/andybalholm/brotli v1.1.1 // indirect
	github.com/cenkalti/backoff/v4 v4.3.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/go-ego/gse v1.0.0 // indirect
	github.com/go-faster/city v1.0.1 // indirect
	github.com/go-faster/errors v0.7.1 // indirect
	github.com/go-logr/logr v1.4.3 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-sql-driver/mysql v1.9.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.22.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.7.2 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/paulmach/orb v0.11.1 // indirect
	github.com/pierrec/lz4/v4 v4.1.22 // indirect
	github.com/redis/go-redis/v9 v9.11.0 // indirect
	github.com/segmentio/asm v1.2.0 // indirect
	github.com/shopspring/decimal v1.4.0 // indirect
	github.com/vcaesar/cedar v0.20.2 // indirect
	go.opentelemetry.io/auto/sdk v1.1.0 // indirect
	go.opentelemetry.io/otel v1.35.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc v1.29.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp v1.29.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.29.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.29.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.29.0 // indirect
	go.opentelemetry.io/otel/metric v1.35.0 // indirect
	go.opentelemetry.io/otel/sdk v1.35.0 // indirect
	go.opentelemetry.io/otel/sdk/metric v1.29.0 // indirect
	go.opentelemetry.io/otel/trace v1.35.0 // indirect
	go.opentelemetry.io/proto/otlp v1.3.1 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.27.0 // indirect
	golang.org/x/crypto v0.33.0 // indirect
	golang.org/x/net v0.35.0 // indirect
	golang.org/x/sync v0.11.0 // indirect
	golang.org/x/sys v0.30.0 // indirect
	golang.org/x/text v0.22.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20240822170219-fc7c04adadcd // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240822170219-fc7c04adadcd // indirect
	google.golang.org/grpc v1.65.0 // indirect
	google.golang.org/protobuf v1.34.2 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	trpc.group/trpc-go/trpc-a2a-go v0.2.6-0.20260721084546-18c8244d0acb // indirect
	trpc.group/trpc-go/trpc-agent-go/storage/clickhouse v1.1.2-0.20260108033914-7a20241f1ad5 // indirect
	trpc.group/trpc-go/trpc-agent-go/storage/mysql v0.5.0 // indirect
	trpc.group/trpc-go/trpc-agent-go/storage/postgres v0.8.0 // indirect
	trpc.group/trpc-go/trpc-agent-go/storage/redis v0.2.0 // indirect
)

replace trpc.group/trpc-go/trpc-agent-go => ../../..

replace trpc.group/trpc-go/trpc-agent-go/session/redis => ../../../session/redis

replace trpc.group/trpc-go/trpc-agent-go/storage/redis => ../../../storage/redis

replace trpc.group/trpc-go/trpc-agent-go/memory/redis => ../../../memory/redis

replace trpc.group/trpc-go/trpc-agent-go/session/postgres => ../../../session/postgres

replace trpc.group/trpc-go/trpc-agent-go/storage/postgres => ../../../storage/postgres

replace trpc.group/trpc-go/trpc-agent-go/memory/postgres => ../../../memory/postgres

replace trpc.group/trpc-go/trpc-agent-go/session/mysql => ../../../session/mysql

replace trpc.group/trpc-go/trpc-agent-go/storage/mysql => ../../../storage/mysql

replace trpc.group/trpc-go/trpc-agent-go/memory/mysql => ../../../memory/mysql

replace trpc.group/trpc-go/trpc-agent-go/session/clickhouse => ../../../session/clickhouse

replace trpc.group/trpc-go/trpc-agent-go/storage/clickhouse => ../../../storage/clickhouse
