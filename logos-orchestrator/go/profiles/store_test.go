package profiles

import (
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestCentralProfilesOnLiquibaseDatabase(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated orchestrator test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatal(database, err)
	}
	ctx := t.Context()
	store := Store{DB: db}
	prefix := "profile-contract-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	ids := []int64{}
	defer func() {
		for _, id := range ids {
			if _, err := db.Exec("DELETE FROM providers WHERE id=$1", id); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.Exec("DELETE FROM model_calibrations WHERE model_name=$1", prefix); err != nil {
			t.Error(err)
		}
	}()
	for i := 0; i < 2; i++ {
		var id int64
		if err := db.QueryRow("INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id", prefix+strconv.Itoa(i)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	dst, src := ids[0], ids[1]
	if err := store.UpdateKeys(ctx, dst, Report{Keys: map[string]string{prefix: "KEY"}, Counts: map[string]int{prefix: 2}, Fingerprints: map[string]string{prefix: "F1"}}); err != nil {
		t.Fatal(err)
	}
	if rows, err := store.Load(ctx, dst, nil); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	var snapshot int64
	if err := db.QueryRow(`INSERT INTO model_calibrations(model_name,calibration_key_hash,source_provider_id,profile,calibrated_at)
	VALUES($1,'KEY',$2,'{"tensor_parallel_size":2,"residency_source":"calibrated","calibrated_footprint_mb":90,"calibration_max_model_len":8000,"min_kv_cache_mb":1024,"max_kv_cache_mb":2048}',CURRENT_TIMESTAMP) RETURNING id`, prefix, src).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if err := store.Offer(ctx, dst, []string{prefix}, true); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Load(ctx, dst, []string{prefix})
	if err != nil {
		t.Fatal(err)
	}
	p := rows[prefix]
	if string(p["calibration_origin"]) != `"shared"` || string(p["calibration_id"]) != strconv.FormatInt(snapshot, 10) || string(p["calibration_stale"]) != "false" || string(p["base_residency_mb"]) != "90" {
		t.Fatal(p)
	}
	if err := store.Offer(ctx, dst, []string{prefix}, true); err != nil {
		t.Fatal(err)
	}
	var adoptions int
	if err := db.QueryRow("SELECT adoptions FROM model_calibrations WHERE id=$1", snapshot).Scan(&adoptions); err != nil || adoptions != 1 {
		t.Fatal(adoptions, err)
	}
	if err := store.UpdateKeys(ctx, dst, Report{Keys: map[string]string{prefix: "KEY"}, Counts: map[string]int{prefix: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Offer(ctx, dst, []string{prefix}, false); err != nil {
		t.Fatal(err)
	}
	rows, err = store.Load(ctx, dst, []string{prefix})
	if err != nil || rows[prefix]["calibration_id"] != nil || string(rows[prefix]["sync_revision"]) != "2" {
		b, _ := json.Marshal(rows)
		t.Fatal(string(b), err)
	}
	var fp string
	var maxLen int
	if err := db.QueryRow("SELECT config_fingerprint,max_reported_context_length FROM model_profiles WHERE provider_id=$1 AND model_name=$2", dst, prefix).Scan(&fp, &maxLen); err != nil || fp != "F1" || maxLen != 8000 {
		t.Fatal(fp, maxLen, err)
	}
}

func TestLocalEchoLinksOnceAndPreservesMeasurementsBeneathOverrides(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated orchestrator test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatal(database, err)
	}
	ctx := t.Context()
	store := Store{DB: db}
	name := "echo-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var id int64
	if err := db.QueryRow("INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id", name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, e := db.Exec("DELETE FROM providers WHERE id=$1", id)
		if e != nil {
			t.Error(e)
		}
		_, e = db.Exec("DELETE FROM model_calibrations WHERE model_name=$1", name)
		if e != nil {
			t.Error(e)
		}
	}()
	p := parsed(t, `{"sync_revision":0,"max_context_length":4096,"base_residency_mb":800}`)
	if _, err := store.Echo(ctx, id, map[string]Profile{name: p}); err != nil {
		t.Fatal(err)
	}
	cal := parsed(t, `{"sync_revision":0,"calibration_origin":"local","calibration_key_hash":"needle","last_measured_epoch":1700000000.331,"residency_source":"calibrated","calibrated_footprint_mb":108,"base_residency_mb":999,"max_context_length":32768,"overridden_fields":["base_residency_mb","max_context_length"],"calibration_key":{"hw":"fixture"}}`)
	cal["host_ram_mb"] = json.RawMessage("4096")
	cal["fixed_calibration_context"] = json.RawMessage("4096")
	cal["config_fingerprint"] = json.RawMessage(`"measured"`)
	cal["calibration_key"] = json.RawMessage(`{"hw":"fixture","vllm_version":"0.34.0"}`)
	cal["calibration_runtime"] = json.RawMessage(`{"vllm_version":"echo"}`)
	cal["calibrations_by_tp"] = json.RawMessage(`[{"tp":1,"host_ram_mb":1024},{"tp":2,"host_ram_mb":2048}]`)
	res, err := store.Echo(ctx, id, map[string]Profile{name: cal})
	if err != nil || len(res.Changed) != 1 || len(res.Rejected) != 0 {
		t.Fatal(res, err)
	}
	res, err = store.Echo(ctx, id, map[string]Profile{name: cal})
	if err != nil || len(res.Changed) != 0 || len(res.Rejected) != 1 {
		t.Fatal(res, err)
	}
	rows, err := store.Load(ctx, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows[name]; string(r["sync_revision"]) != "1" || string(r["base_residency_mb"]) != "108" || string(r["max_context_length"]) != "4096" || string(r["calibration_origin"]) != `"local"` {
		t.Fatal(r)
	}
	runtime := parsed(t, string(rows[name]["calibration_runtime"]))
	if sqlText(runtime, "config_fingerprint") != "measured" || sqlText(runtime, "vllm_version") != "0.34.0" {
		t.Fatal("missing measured runtime", runtime)
	}
	var fixed bool
	if err := db.QueryRow(`SELECT profile->>'fixed_calibration_context'='4096' AND NOT (profile ? 'calibration_runtime')
        FROM model_calibrations WHERE source_provider_id=$1`, id).Scan(&fixed); err != nil || !fixed {
		t.Fatal("invalid fixed calibration snapshot", err)
	}
	// A worker's high-water mark stays local. Each TP measurement follows the shared calibration.
	var measured bool
	if err := db.QueryRow(`SELECT NOT (profile ? 'host_ram_mb') AND profile->'calibrations_by_tp'=$2::jsonb
        FROM model_calibrations WHERE source_provider_id=$1`, id, string(cal["calibrations_by_tp"])).Scan(&measured); err != nil || !measured || string(rows[name]["host_ram_mb"]) != "4096" {
		t.Fatal("calibration and worker host RAM were mixed", err)
	}
	var count, high int
	var base float64
	if err := db.QueryRow("SELECT count(*) FROM model_calibrations WHERE source_provider_id=$1", id).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if err := db.QueryRow("SELECT max_reported_context_length,base_residency_mb FROM model_profiles WHERE provider_id=$1", id).Scan(&high, &base); err != nil || high != 32768 || base != 999 {
		t.Fatal(high, base, err)
	}
	cal["sync_revision"] = json.RawMessage("1")
	cal["last_measured_epoch"] = json.RawMessage("1700000001.331")
	cal["calibrated_footprint_mb"] = json.RawMessage("110")
	res, err = store.Echo(ctx, id, map[string]Profile{name: cal})
	if err != nil || len(res.Changed) != 1 {
		t.Fatal(res, err)
	}
	if err := db.QueryRow("SELECT sum(confirmations) FROM model_calibrations WHERE source_provider_id=$1", id).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}
