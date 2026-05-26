package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	apiKey  string
	port    string
	version = "dev"
	commit  = "none"
)

func fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		fatal("required environment variable not set", "var", key)
	}
	return v
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func gauge(name, help string) prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
}

func counter(name, help string) prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
}

func parseInterval(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		slog.Warn("invalid duration, falling back to default", "key", key, "value", v, "default", def, "err", err)
		return def
	}
	return d
}

func main() {
	logLevel := slog.LevelInfo
	badLevel := os.Getenv("LOG_LEVEL")
	if badLevel != "" {
		if err := logLevel.UnmarshalText([]byte(badLevel)); err == nil {
			badLevel = ""
		}
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})))
	if badLevel != "" {
		slog.Warn("invalid LOG_LEVEL, falling back to info", "value", badLevel)
	}

	apiKey = mustEnv("OCTOPUS_API_KEY")
	port = envOrDefault("PORT", "9359")
	pollInterval := parseInterval("POLL_INTERVAL", 60*time.Second)
	slog.Info("starting octopus_exporter", "version", version, "commit", commit, "poll_interval", pollInterval)

	token, err := getKrakenToken(apiKey)
	if err != nil {
		fatal("failed to get initial token", "err", err)
	}

	slog.Info("discovering meters from account")
	candidates, err := getMeters(token)
	if err != nil {
		fatal("failed to discover meters", "err", err)
	}

	elecMeter, err := resolveMeter(candidates, electricity)
	if err != nil {
		fatal("failed to resolve electricity meter", "err", err)
	}
	if elecMeter == nil {
		fatal("no electricity smart meter found on account")
	}

	gasMeter, err := resolveMeter(candidates, gas)
	if err != nil {
		fatal("failed to resolve gas meter", "err", err)
	}
	if gasMeter == nil {
		slog.Info("no gas smart meter found — gas metrics disabled")
	}

	solarMeter, err := resolveMeter(candidates, solar)
	if err != nil {
		fatal("failed to resolve solar export meter", "err", err)
	}
	if solarMeter == nil {
		slog.Info("no solar export meter found — solar metrics disabled")
	}

	// --- Metrics ---

	// Electricity telemetry (live, from GraphQL)
	elecDemand := gauge("octopus_electricity_demand_watts", "Live electricity demand in watts")
	elecLastRead := gauge("octopus_electricity_last_read_timestamp", "Unix timestamp of last electricity reading")

	// Electricity consumption (half-hourly kWh, from REST)
	elecConsumption := gauge("octopus_electricity_consumption_kwh", "Half-hourly electricity consumption in kWh")
	elecConsumptionInterval := gauge("octopus_electricity_consumption_interval_timestamp", "Unix timestamp of the start of the latest consumption interval")

	// Electricity tariff
	elecUnitRate := gauge("octopus_electricity_unit_rate_pence", "Current electricity unit rate in pence per kWh")
	elecStandingCharge := gauge("octopus_electricity_standing_charge_pence", "Current electricity standing charge in pence per day")

	// Account
	accountBalance := gauge("octopus_account_balance_pence", "Account balance in pence (positive = credit, negative = debit)")

	// Exporter health
	exporterUp := gauge("octopus_up", "1 if the last poll cycle completed without errors, 0 otherwise")
	lastPollTimestamp := gauge("octopus_last_poll_timestamp", "Unix timestamp of the last completed poll cycle")
	pollErrors := counter("octopus_poll_errors_total", "Total number of collector errors per poll cycle")
	tokenRefreshCount := counter("octopus_token_refreshes_total", "Total number of successful JWT token refreshes")
	rateLimitRetries = counter("octopus_rate_limit_retries_total", "Total number of 429 rate-limit retries across all requests")

	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "octopus_build_info",
		Help: "Build metadata exposed as a constant gauge (always 1).",
	}, []string{"version", "commit"})
	buildInfo.WithLabelValues(version, commit).Set(1)

	toRegister := []prometheus.Collector{
		elecDemand, elecLastRead,
		elecConsumption, elecConsumptionInterval,
		elecUnitRate, elecStandingCharge,
		accountBalance,
		exporterUp, lastPollTimestamp, pollErrors, tokenRefreshCount, rateLimitRetries,
		buildInfo,
	}

	var (
		gasDemand              prometheus.Gauge
		gasLastRead            prometheus.Gauge
		gasConsumption         prometheus.Gauge
		gasConsumptionInterval prometheus.Gauge
		gasUnitRate            prometheus.Gauge
		gasStandCharge         prometheus.Gauge
	)
	if gasMeter != nil {
		gasDemand = gauge("octopus_gas_demand_watts", "Live gas demand in watts")
		gasLastRead = gauge("octopus_gas_last_read_timestamp", "Unix timestamp of last gas reading")
		gasConsumption = gauge("octopus_gas_consumption_kwh", "Half-hourly gas consumption in kWh")
		gasConsumptionInterval = gauge("octopus_gas_consumption_interval_timestamp", "Unix timestamp of the start of the latest gas consumption interval")
		gasUnitRate = gauge("octopus_gas_unit_rate_pence", "Current gas unit rate in pence per kWh")
		gasStandCharge = gauge("octopus_gas_standing_charge_pence", "Current gas standing charge in pence per day")
		toRegister = append(toRegister, gasDemand, gasLastRead, gasConsumption, gasConsumptionInterval, gasUnitRate, gasStandCharge)
	}

	var (
		solarExportWatts    prometheus.Gauge
		solarLastRead       prometheus.Gauge
		solarExport         prometheus.Gauge
		solarExportInterval prometheus.Gauge
		solarExportRate     prometheus.Gauge
	)
	if solarMeter != nil {
		solarExportWatts = gauge("octopus_solar_export_watts", "Live electricity export (solar) to the grid in watts")
		solarLastRead = gauge("octopus_solar_last_read_timestamp", "Unix timestamp of last solar export reading")
		solarExport = gauge("octopus_solar_export_kwh", "Half-hourly electricity exported to the grid in kWh")
		solarExportInterval = gauge("octopus_solar_export_interval_timestamp", "Unix timestamp of the start of the latest solar export interval")
		solarExportRate = gauge("octopus_solar_export_rate_pence", "Current export (outgoing) unit rate in pence per kWh")
		toRegister = append(toRegister, solarExportWatts, solarLastRead, solarExport, solarExportInterval, solarExportRate)
	}

	prometheus.MustRegister(toRegister...)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		slog.Info("serving metrics", "addr", ":"+port+"/metrics")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("HTTP server failed", "err", err)
		}
	}()

	// tokenMu guards token across concurrent poll goroutines.
	var tokenMu sync.RWMutex

	// withToken calls fn with the current token, refreshing once on JWT expiry.
	withToken := func(fn func(string) error) error {
		tokenMu.RLock()
		t := token
		tokenMu.RUnlock()

		err := fn(t)
		if !errors.Is(err, errTokenExpired) {
			return err
		}

		// Only one goroutine refreshes; others will pick up the new token.
		tokenMu.Lock()
		if token == t {
			newT, e := getKrakenToken(apiKey)
			if e != nil {
				tokenMu.Unlock()
				slog.Error("token refresh failed", "err", e)
				return err
			}
			token = newT
			tokenRefreshCount.Inc()
		}
		newT := token
		tokenMu.Unlock()

		return fn(newT)
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	poll := func() {
		var (
			wg        sync.WaitGroup
			failedAny atomic.Bool
		)

		fail := func(msg string, args ...any) {
			slog.Error(msg, args...)
			pollErrors.Inc()
			failedAny.Store(true)
		}

		collect := func(name string, fn func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := fn()
				switch {
				case err == nil:
				case errors.Is(err, errNoTelemetryData):
					slog.Warn("no telemetry data", "collector", name)
				case errors.Is(err, errNoConsumptionData):
					slog.Info("no consumption data", "collector", name)
				default:
					fail(name+" error", "err", err)
				}
			}()
		}

		// Solar export shares the physical meter/device with the import meter on
		// most installs, so we can read live export watts from the same telemetry
		// call rather than spending a second request.
		solarSharesDevice := solarMeter != nil && solarMeter.deviceID != "" && solarMeter.deviceID == elecMeter.deviceID

		// Electricity telemetry (live demand)
		if elecMeter.deviceID != "" {
			collect("electricity telemetry", func() error {
				return withToken(func(t string) error {
					reading, err := getLiveConsumption(t, elecMeter.deviceID)
					if err != nil {
						return err
					}
					elecDemand.Set(float64(reading.Demand))
					if ts, err := time.Parse(time.RFC3339, reading.ReadAt); err == nil {
						elecLastRead.Set(float64(ts.Unix()))
					}
					if solarSharesDevice {
						solarExportWatts.Set(float64(reading.Export))
						if ts, err := time.Parse(time.RFC3339, reading.ReadAt); err == nil {
							solarLastRead.Set(float64(ts.Unix()))
						}
					}
					return nil
				})
			})
		}

		// Solar telemetry on a distinct export device (rare).
		if solarMeter != nil && solarMeter.deviceID != "" && !solarSharesDevice {
			collect("solar telemetry", func() error {
				return withToken(func(t string) error {
					reading, err := getLiveConsumption(t, solarMeter.deviceID)
					if err != nil {
						return err
					}
					solarExportWatts.Set(float64(reading.Export))
					if ts, err := time.Parse(time.RFC3339, reading.ReadAt); err == nil {
						solarLastRead.Set(float64(ts.Unix()))
					}
					return nil
				})
			})
		}

		// Gas telemetry (live demand)
		if gasMeter != nil && gasMeter.deviceID != "" {
			collect("gas telemetry", func() error {
				return withToken(func(t string) error {
					reading, err := getLiveConsumption(t, gasMeter.deviceID)
					if err != nil {
						return err
					}
					gasDemand.Set(float64(reading.Demand))
					if ts, err := time.Parse(time.RFC3339, reading.ReadAt); err == nil {
						gasLastRead.Set(float64(ts.Unix()))
					}
					return nil
				})
			})
		}

		// Electricity half-hourly consumption (REST)
		if elecMeter.mpan != "" && elecMeter.serial != "" {
			collect("electricity consumption", func() error {
				c, err := getLatestConsumption(electricity, elecMeter.mpan, elecMeter.serial, apiKey)
				if err != nil {
					return err
				}
				elecConsumption.Set(c.KWh)
				elecConsumptionInterval.Set(float64(c.IntervalStart.Unix()))
				return nil
			})
		}

		// Gas half-hourly consumption (REST)
		if gasMeter != nil && gasMeter.mprn != "" && gasMeter.serial != "" {
			collect("gas consumption", func() error {
				c, err := getLatestConsumption(gas, gasMeter.mprn, gasMeter.serial, apiKey)
				if err != nil {
					return err
				}
				gasConsumption.Set(c.KWh)
				gasConsumptionInterval.Set(float64(c.IntervalStart.Unix()))
				return nil
			})
		}

		// Solar half-hourly export (REST; uses the electricity meter-point path with the export MPAN)
		if solarMeter != nil && solarMeter.mpan != "" && solarMeter.serial != "" {
			collect("solar export", func() error {
				c, err := getLatestConsumption(electricity, solarMeter.mpan, solarMeter.serial, apiKey)
				if err != nil {
					return err
				}
				solarExport.Set(c.KWh)
				solarExportInterval.Set(float64(c.IntervalStart.Unix()))
				return nil
			})
		}

		// Tariff rates (result needed for optional agile lookup after wg.Wait)
		var collectedRates *tariffRates
		collect("rates", func() error {
			return withToken(func(t string) error {
				r, err := getRates(t)
				if err != nil {
					return err
				}
				collectedRates = r
				return nil
			})
		})

		// Account balance
		collect("account balance", func() error {
			return withToken(func(t string) error {
				balance, err := getAccountBalance(t)
				if err != nil {
					return err
				}
				accountBalance.Set(balance)
				return nil
			})
		})

		wg.Wait()

		// Agile rate depends on the rates result, so it runs after the parallel phase.
		if collectedRates != nil {
			unitRate := collectedRates.ElectricityUnitRate
			if collectedRates.ElectricityIsAgile && collectedRates.ElectricityProductCode != "" && collectedRates.ElectricityTariffCode != "" {
				agileRate, err := getCurrentAgileRate(collectedRates.ElectricityProductCode, collectedRates.ElectricityTariffCode, apiKey)
				if err != nil {
					fail("agile rate error", "err", err)
				} else {
					unitRate = agileRate
				}
			}
			elecUnitRate.Set(unitRate)
			elecStandingCharge.Set(collectedRates.ElectricityStandingCharge)
			if gasMeter != nil {
				gasUnitRate.Set(collectedRates.GasUnitRate)
				gasStandCharge.Set(collectedRates.GasStandingCharge)
			}
			if solarMeter != nil && collectedRates.SolarHasExport {
				solarExportRate.Set(collectedRates.SolarExportRate)
			}
		}

		if failedAny.Load() {
			exporterUp.Set(0)
		} else {
			exporterUp.Set(1)
		}
		lastPollTimestamp.Set(float64(time.Now().Unix()))
	}

	poll()
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutdown signal received, draining HTTP server")
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				slog.Error("HTTP shutdown error", "err", err)
			}
			return
		case <-ticker.C:
			poll()
		}
	}
}
