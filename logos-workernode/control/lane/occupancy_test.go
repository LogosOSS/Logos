package lane

import (
	"testing"

	"logos.local/worker/device"
	"logos.local/worker/settings"
)

func TestAllGPUsRequireCompleteInventory(t *testing.T) {
	gpu := func(i int, health string) device.Info {
		d := device.Info{Health: health}
		d.Extra.Index = i
		return d
	}
	first, second := gpu(0, "ok"), gpu(1, "ok")
	c := defaults()
	for _, tc := range []struct {
		snapshot device.Summary
		want     string
	}{
		{device.Summary{Mode: "nvidia", Devices: []device.Info{second, first}}, "0"},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{second}}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{first, first}}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{first}, Degraded: "partial"}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{first}, Faults: []string{"missing"}}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{first}, Faulted: []int{1}}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{gpu(0, "faulted"), second}}, ""},
		{device.Summary{Mode: "nvidia", Devices: []device.Info{first, gpu(1, "degraded")}}, ""},
		{device.Summary{Mode: "none", Devices: []device.Info{first}}, ""},
		{device.Summary{}, ""},
	} {
		if got := c.OccupiedGPUs("all", nil, tc.snapshot); got != tc.want {
			t.Errorf("summary %+v: occupied %q, want %q", tc.snapshot, got, tc.want)
		}
	}
}

func TestOccupancyUsesFinalParallelism(t *testing.T) {
	for _, tc := range []struct {
		tp            int
		local, global []string
		want          string
	}{
		{2, nil, nil, "1,0"},
		{2, []string{"--tensor-parallel-size", "1"}, nil, "1"},
		{1, []string{"--tensor-parallel-size=2", "--pipeline-parallel-size", "2"}, nil, "1,0,3,2"},
		{1, []string{"-tp", "2", "-dp", "2"}, nil, "1,0,3,2"},
		{1, nil, []string{"--tensor-parallel-size", "2"}, "1,0"},
		{1, []string{"--tensor-parallel-size", "1"}, []string{"--tensor-parallel-size", "2"}, "1"},
		{1, []string{"--tensor-parallel-size", "x"}, nil, ""},
	} {
		c := defaults()
		c.Engine.TP, c.Engine.Args = tc.tp, tc.local
		if got := c.OccupiedGPUs("1,0,3,2", tc.global, device.Summary{}); got != tc.want {
			t.Errorf("parallelism %+v, got %q", tc, got)
		}
	}
}

func TestPlacementChecksFinalEnvironmentWhenDeviceFaulted(t *testing.T) {
	snap := device.Summary{NvidiaAvailable: true, Faulted: []int{0}}
	for _, tc := range []struct {
		selector, key, value string
		allowed              bool
	}{
		{"1", "CUDA_VISIBLE_DEVICES", "0", false},
		{"", "CUDA_VISIBLE_DEVICES", "2,0", false},
		{"1", "CUDA_VISIBLE_DEVICES", "GPU-example", false},
		{"1", "CUDA_DEVICE_ORDER", "FASTEST_FIRST", false},
		{"", "CUDA_VISIBLE_DEVICES", "2", true},
	} {
		c := defaults()
		c.GPUs = tc.selector
		c.Engine.Env[tc.key] = tc.value
		placed, err := Place(c, settings.Defaults(), snap, nil, nil, nil)
		if (err == nil) != tc.allowed || tc.allowed && placed.Engine.Env[tc.key] != tc.value {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
