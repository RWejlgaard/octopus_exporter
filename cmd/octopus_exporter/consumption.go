package main

import (
	"errors"
	"fmt"
	"net/url"
	"time"
)

var errNoConsumptionData = errors.New("no consumption data in last 7 days")

type consumptionReading struct {
	KWh           float64
	IntervalStart time.Time
}

func getLatestConsumption(kind meterKind, id, serial, key string) (*consumptionReading, error) {
	var path string
	switch kind {
	case electricity:
		path = fmt.Sprintf("/v1/electricity-meter-points/%s/meters/%s/consumption/", id, serial)
	case gas:
		path = fmt.Sprintf("/v1/gas-meter-points/%s/meters/%s/consumption/", id, serial)
	}

	// Consumption data can lag significantly — meters that report once a day can be
	// 24–48h behind — so use a wide window and take the latest entry. The interval
	// timestamp metric tells consumers how stale the latest reading actually is.
	result, err := doREST(path, url.Values{
		"period_from": {time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339)},
		"order_by":    {"period"},
	}, key)
	if err != nil {
		return nil, err
	}

	results := toSlice(result["results"])
	if len(results) == 0 {
		return nil, errNoConsumptionData
	}

	latest, ok := results[len(results)-1].(map[string]any)
	if !ok {
		return nil, errors.New("unexpected API response: invalid result entry")
	}
	kwh, _ := latest["consumption"].(float64)
	startStr, ok := latest["interval_start"].(string)
	if !ok {
		return nil, errors.New("unexpected API response: missing interval_start")
	}
	start, err := time.Parse(time.RFC3339, startStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse interval_start: %w", err)
	}

	return &consumptionReading{KWh: kwh, IntervalStart: start}, nil
}
