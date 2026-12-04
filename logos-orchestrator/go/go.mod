module logos.local/orchestrator

go 1.26.11

require (
	github.com/coder/websocket v1.8.15
	github.com/lib/pq v1.12.3
	github.com/yalue/onnxruntime_go v1.38.0
	golang.org/x/text v0.44.0
	logos.local/gateway v0.0.0
)

replace logos.local/gateway => ../../logos-gateway
