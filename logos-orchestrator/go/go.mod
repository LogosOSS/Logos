module logos.local/orchestrator

go 1.26.11

require logos.local/gateway v0.0.0

require (
	github.com/coder/websocket v1.8.15
	github.com/lib/pq v1.12.3
	golang.org/x/text v0.44.0
)

replace logos.local/gateway => ../../logos-gateway
