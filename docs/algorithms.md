# Training metrics & algorithms

Formulas behind the Training Load and Shape & Prognosis dashboards, implemented as
SQL functions in `internal/store/schema.sql` on top of the `activities` + `samples`
tables.

All TRIMP-derived metrics need only duration + heart rate (per-second HR preferred),
summed per calendar day across all sports. VO2max/prognosis metrics additionally need
distance and the athlete's HRmax/HRrest/sex (dashboard variables).

## TRIMP (per activity)

Banister (1991), computed over the full HR time series (per-sample integration), not avg HR:

```
HRr        = (HR - HRrest) / (HRmax - HRrest)          # heart rate reserve, per sample
male:    dTRIMP = dt_min * HRr * 0.64 * e^(1.92 * HRr)
female:  dTRIMP = dt_min * HRr * 0.86 * e^(1.67 * HRr)
TRIMP      = sum over samples
```

Daily TRIMP = sum over all activities that day; rest days count as 0.

## ATL / CTL / TSB / A:C

Coggan-style exponentially weighted averages of daily TRIMP:

```
ATL_d = ATL_{d-1} + (TRIMP_d - ATL_{d-1}) / 7          # "Fatigue", 7-day window
CTL_d = CTL_{d-1} + (TRIMP_d - CTL_{d-1}) / 42         # "Fitness", 42-day window
TSB   = CTL - ATL                                      # "Stress Balance"; positive = fresh
A:C   = ATL / CTL                                      # "Workload Ratio"
```

The dashboards display ATL/CTL as a percentage of the athlete's all-time max.
A:C thresholds: < 0.80 undertraining, 0.80–1.30 optimal, 1.30–1.50 overreaching,
> 1.50 overtraining risk.

## Monotony and Training strain (7-day window)

Daily TRIMP over last 7 days, population stddev, rest days as 0:

```
Monotony        = avg(TRIMP) / (stddev(TRIMP) + avg(TRIMP))    # range 0.29–1.0
Training strain = sum(TRIMP) * Monotony / 0.5
```

Monotony < 0.6 recommendable, > 0.67 critical (Foster 1998, rescaled form).

## Rest days and Easy TRIMP

- **Rest days**: zero-load days until TSB reaches 0, from the EWMA decay rates.
  Closed form: `max(0, ln(ATL/CTL) / ln((41/42)/(6/7)))`.
- **Easy TRIMP**: max TRIMP tomorrow that keeps TSB at 0:
  `T = (CTL*41/42 - ATL*6/7) / (1/7 - 1/42)`

## Injury risk

Function of A:C only (Blanch & Gabbett 2016). Fitted quadratic through the published
risk table:

```
risk_multiplier(x) = 1.995*x^2 - 3.685*x + 2.35        # x = A:C ratio
```

Baseline 1.0 at x = 0.50; minimum ≈ 0.65 at x ≈ 0.92; 2.96 at x = 2.0.

## Effective VO2max (per run with HR data)

Daniels/Gilbert (1978). Velocity `v` in m/min, time in minutes, HR% = avgHR/HRmax:

```
VO2_demand(v) = -4.6 + 0.182258*v + 0.000104*v^2                       # ml/kg/min
pct_max(min)  = 0.8 + 0.1894393*e^(-0.012778*min) + 0.2989558*e^(-0.1932605*min)
VDOT_by_time  = VO2_demand(dist_m/time_min) / pct_max(time_min)        # from a race result

pct_vVO2max(HR%) = exp((HR% - 1.00466) / 0.68725)                      # log HR mapping

per-activity estimate:
  v_avg            = 60 * 1000 * distance_km / seconds                 # m/min
  v_100pct         = v_avg / pct_vVO2max(HR%)
  effective_vo2max = VO2_demand(v_100pct) * correction_factor
```

Clamp to [15, 90]. **Correction factor** is a manual calibration knob (0.50–2.00):
tune it so the prediction for a known recent race matches reality.

**Current shape** = duration-weighted average of per-run values over last 30 days:
`shape = sum(vo2max_i * seconds_i) / sum(seconds_i)`.

Optional elevation correction (Peter Greif, not implemented):
`corrected_km = km + (2*ascent_m - 1*descent_m)/1000`, feeding the pace above.

## Marathon shape ("basic endurance", 0–100%)

Running only. Defaults: weekly-km window 182 days, long-run window 70 days,
long-run threshold 13 km, weights 0.67 / 0.33, min VO2max 25.

```
target_week_km    = max(VO2max, 10)^1.135
target_longjog_km = ln(VO2max / 4) * 12 - 13

weekkm_pct  = (km_in_window * 7 / window_days) / target_week_km
points(run) = (2 - (2/70)*age_days) * ((km - 13) / target_longjog_km)^2   # runs > 13 km, last 70 d
longjog_pct = sum(points) * 7 / 70

marathon_shape = round(100 * (0.67*weekkm_pct + 0.33*longjog_pct))        # cap at 100
```

## Race prognosis (four models)

Predicted for 1 / 3 / 5 / 10 / 21.1 / 42.2 km. The Jack Daniels model reflects
current shape; the other three extrapolate from reference results (our stand-in:
the fastest training efforts by Daniels race-equivalent value, `best_results()`).

### Jack Daniels + marathon-shape adjustment (default)

```
required_endurance = d_km^1.23                       # marathon ≈ 100
factor             = max(0, 1 - (required_endurance - marathon_shape)/100)
adjusted_vdot      = vdot * min(1, 0.6 + 0.4*factor)
```

Predicted time: solve `VDOT_by_time(d, t) = adjusted_vdot` for t (bisection; monotone).

### Robert Bock (CPP)

From the two longest top results > 3 km:
`e = ln(t2/t1)/ln(d2/d1)`, `K = t2/d2^e`, `t(d) = K*d^e`. Valid if 132 < K < 1800, 1 < e < 2.

### Herbert Steffny

Chain conversions between anchor distances (seconds):
1500m→3000m: `t*2+20`; 3000m→5k: `(t+20)*1.666`; 5k→10k: `t*2+60`; 10k→HM: `t*2.21`;
HM→M: `t*2.11`; M→100k: `t*3 - max(0, 3h - t)`. Linear pace interpolation between anchors.

### David Cameron

```
f(x_m) = 13.49681 - 0.000030363*x + 835.7114 / x^0.7905
T2     = T1 * (D2/D1) * (f(D1)/f(D2))                # D in meters
```

## Grade adjusted pace (not implemented)

Standard basis is Minetti et al. 2002 (energy cost of gradient running); per segment
with gradient `i` as a fraction:

```
Cr(i) = 155.4*i^5 - 30.4*i^4 - 43.3*i^3 + 46.3*i^2 + 19.5*i + 3.6    # J/kg/m
GAP   = pace / (Cr(i) / 3.6)
```

## Training paces (zones)

Zones as % of HRmax (Zintl & Eisenhut scheme): REKOM ≤ 64%, GA1 60–74%,
GA1/2 69–80%, GA2 74–86%, WSA ≥ 86%. Pace ranges derive from the VDOT velocity
inverse: `v = -876 + sqrt(876^2 + (4.6 + VDOT)/0.000104)` (m/min at 100% vVO2max)
scaled by `pct_vVO2max` at each zone bound.

## Best efforts (personal bests)

Fastest contiguous segment per standard distance (5/10/15 km, half, full) within any
run, from cumulative per-sample distance — a two-pointer O(n) scan per activity
(`compute_best_efforts()`), precomputed into `activity_best_efforts` at ingest.
Wall-clock time, so efforts spanning pauses are penalized.

## References

- Banister, E.W. (1991): TRIMP training-impulse model.
- Coggan, A.: ATL/CTL/TSB performance-management model.
- Foster, C. (1998): training monotony and strain.
- Blanch, P. & Gabbett, T. (2016): acute:chronic workload ratio and injury risk.
- Daniels, J. & Gilbert, J. (1978): VDOT running formulas.
- Minetti, A.E. et al. (2002): energy cost of walking and running at extreme slopes.
- Steffny, H.; Cameron, D.; Bock, R.: race-time prediction models.
- Zintl, F. & Eisenhut, A.: heart-rate training zones.
