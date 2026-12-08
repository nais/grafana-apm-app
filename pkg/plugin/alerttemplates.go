package plugin

// Alert rule templates (#65 Phase 1).
//
// GET /alert-templates/{kind}?namespace=&service=&environment=&fingerprint=&hash=
// renders a RuleFormValues-shaped `defaults` object plus a ready-to-navigate
// Grafana URL (`/alerting/new?defaults=<urlencoded JSON>`). The frontend only
// appends `&returnTo=<current plugin URL>` and navigates — every query shape,
// detected metric name, and datasource UID stays server-side so a Grafana
// `defaults=` contract change is patchable in one place.
//
// The `defaults` shape mirrors Grafana's internal RuleFormValues (the same
// mechanism Grafana's own "New alert rule from panel" uses, see
// public/app/features/alerting/unified/utils/navigation.ts). It is an
// internal contract, so we encode a conservative partial object — Grafana
// merges it over its own form defaults:
//
//	{
//	  "type": "grafana",
//	  "name": "...",
//	  "condition": "C",
//	  "evaluateFor": "5m",
//	  "queries": [
//	    {refId:"A", datasourceUid:"<ds>", queryType:"", relativeTimeRange:{from:600,to:0}, model:{refId:"A", expr:"..."}},
//	    {refId:"B", datasourceUid:"__expr__", model:{type:"reduce", expression:"A", reducer:"last", ...}},
//	    {refId:"C", datasourceUid:"__expr__", model:{type:"threshold", expression:"B", conditions:[{evaluator:{params:[<threshold>], type:"gt"}, ...}]}}
//	  ],
//	  "annotations": [{key,value}...],
//	  "labels": [{key,value}...]
//	}
//
// The threshold lives in the C expression (Grafana-native), not baked into
// the PromQL/LogQL expr — a filtering comparison in the expr would make the
// rule evaluate to NoData whenever it is healthy.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/useragent"
	"github.com/grafana/grafana-plugin-sdk-go/config"
	"github.com/nais/grafana-otel-plugin/pkg/plugin/queries"
)

const (
	// pluginBasePath is the stable URL prefix of this app (docs/url-contract.md).
	pluginBasePath = "/a/nais-apm-app"

	// expressionDatasourceUID is Grafana's reserved UID for server-side expressions.
	expressionDatasourceUID = "__expr__"

	errorRateThreshold      = 0.05 // 5% of requests erroring
	exceptionSpikeThreshold = 10.0 // occurrences per 5m window
	lcpP75ThresholdMs       = 2500 // Google CWV "poor" boundary for LCP

	// SLO burn-rate defaults (Google SRE Workbook, "Multiwindow, Multi-Burn-Rate
	// Alerts"). We ship two of the four canonical tiers: the two that page/ticket
	// on a single RED error-ratio SLI without needing recording rules.
	sloDefaultTarget = 0.999 // 99.9% — the panel's default target
	sloMinTarget     = 0.5   // reject absurd targets; keeps budget math finite
	sloMaxTarget     = 0.999999

	// Fast burn (page): 14.4x budget burn over a 1h long / 5m short window pair —
	// exhausts 2% of a 30d budget in 1h. Slow burn (ticket): 6x over 6h / 30m —
	// exhausts 5% in 6h. Long window is thresholded; short window must agree
	// (gate) so the alert resets quickly once the burn stops.
	sloFastBurnFactor  = 14.4
	sloFastLongWindow  = "1h"
	sloFastShortWin    = "5m"
	sloFastEvaluateFor = "2m"
	sloSlowBurnFactor  = 6.0
	sloSlowLongWindow  = "6h"
	sloSlowShortWin    = "30m"
	sloSlowEvaluateFor = "15m"
)

// alertHashPattern restricts exception hashes to alphanumerics so they can be
// embedded in LogQL line filters and regex alternations without escaping.
var alertHashPattern = regexp.MustCompile(`^[a-zA-Z0-9]+$`)

// ruleFormValuesSchema identifies which RuleFormValues shape the `defaults=`
// object must use. Values are ordered by Grafana major.
type ruleFormValuesSchema int

const (
	// ruleFormValuesV1 is the single shape shipped today — the RuleFormValues
	// contract used by Grafana 10, 11 and 12 (the versions this plugin
	// supports). Grafana 8/9 legacy alerting predates this URL contract and is
	// not supported.
	ruleFormValuesV1 ruleFormValuesSchema = iota
)

// selectRuleFormValuesSchema is the SINGLE version-guard point for the
// `defaults=` contract (#77). That contract mirrors Grafana's INTERNAL,
// unversioned RuleFormValues type
// (public/app/features/alerting/unified/types/rule-form.ts), which can be
// reshaped across Grafana majors — and a shape mismatch silently produces a
// blank rule form rather than an error. Every alert template funnels its shape
// decision through here, so when a future Grafana major reshapes RuleFormValues
// the branch lives in exactly one place, pinned by the golden tests in
// alerttemplates_test.go.
//
// grafanaMajor is the already-detected running Grafana major (see
// grafanaMajorVersion). Do NOT add speculative branches: keep returning
// ruleFormValuesV1 until a real incompatible major ships, then add its case
// here together with the alternate builder and a new golden snapshot.
//
// parameter and switch are the forward-looking version-branch seam (#77).
//
//nolint:unparam // Intentionally returns the one shipped shape today; the
func selectRuleFormValuesSchema(grafanaMajor int) ruleFormValuesSchema {
	switch {
	case grafanaMajor >= 13:
		// Grafana 13+ has not shipped. When it lands, verify the RuleFormValues
		// shape against a fresh "New alert rule from panel" URL and, if it
		// changed, branch here (e.g. `return ruleFormValuesV2`). Until then the
		// v1 shape is still the correct one, so fall through to it.
		return ruleFormValuesV1
	default:
		return ruleFormValuesV1
	}
}

// grafanaMajorVersion reads the running Grafana major from the request context.
// The SDK carries the Grafana version in the User-Agent it stamps on every
// backend call (e.g. "12.4.0"); it is "0.0.0" when unknown, yielding 0 here —
// which the version guard treats as "assume the current supported shape".
func grafanaMajorVersion(ctx context.Context) int {
	version := useragent.FromContext(ctx).GrafanaVersion()
	major, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return n
}

// alertKeyValue mirrors the KVObject entries in Grafana's RuleFormValues
// annotations/labels arrays.
type alertKeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// alertRelativeTimeRange mirrors Grafana's RelativeTimeRange (seconds before now).
type alertRelativeTimeRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// alertQuery mirrors Grafana's AlertQuery.
type alertQuery struct {
	RefID             string                  `json:"refId"`
	QueryType         string                  `json:"queryType"`
	RelativeTimeRange *alertRelativeTimeRange `json:"relativeTimeRange,omitempty"`
	DatasourceUID     string                  `json:"datasourceUid"`
	Model             map[string]any          `json:"model"`
}

type alertFolder struct {
	Title string `json:"title"`
	UID   string `json:"uid"`
}

// ruleFormDefaults is the partial RuleFormValues we pre-fill. Grafana merges
// it with its own form defaults, so anything omitted (evaluation group
// or a folder without an exact team match) is chosen in the editor.
type ruleFormDefaults struct {
	Type          string          `json:"type"`
	Name          string          `json:"name"`
	Condition     string          `json:"condition"`
	EvaluateFor   string          `json:"evaluateFor"`
	NoDataState   string          `json:"noDataState,omitempty"`
	ExecErrState  string          `json:"execErrState,omitempty"`
	ManualRouting bool            `json:"manualRouting"`
	Queries       []alertQuery    `json:"queries"`
	Annotations   []alertKeyValue `json:"annotations"`
	Labels        []alertKeyValue `json:"labels"`
	Folder        *alertFolder    `json:"folder,omitempty"`
}

// alertTemplateResponse is the resource endpoint payload.
type alertTemplateResponse struct {
	// URL is ready to navigate to after appending &returnTo=<encoded url>.
	URL string `json:"url"`
	// Defaults is the decoded object, exposed for debugging/tests.
	Defaults ruleFormDefaults `json:"defaults"`
}

// alertTemplateKinds is the set the switch below handles, used only to tell a
// known kind that cannot render a PrometheusRule (400) from a typo (404).
var alertTemplateKinds = map[string]bool{
	"error-rate": true, "exception-spike": true, "web-vitals": true,
	"new-exceptions": true, "slo-burn-rate": true,
	"crash-loop-back-off": true, "custom": true,
}

func (a *App) handleAlertTemplate(w http.ResponseWriter, req *http.Request) {
	if !requireGET(w, req) {
		return
	}

	q := req.URL.Query()
	namespace := queries.ParseNamespace(q.Get("namespace"))
	service := queries.MustSanitizeLabel(q.Get("service"))
	if !requireServiceParam(w, service) {
		return
	}
	env := parseEnvironment(req)
	fingerprint := queries.MustSanitizeLabel(q.Get("fingerprint"))
	hashes := parseAlertHashes(q.Get("hash"))

	// `?format=prometheusrule` renders the same detection as a copy-pasteable
	// PrometheusRule manifest instead of a Grafana rule-form prefill (#123
	// Phase 1). Only new-exceptions has a Mimir-side equivalent today — it is
	// the one detection backed by a shipped recording rule.
	if q.Get("format") == "prometheusrule" {
		switch kind := req.PathValue("kind"); {
		case kind == "new-exceptions":
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = io.WriteString(w, a.newExceptionsPrometheusRule(req.Context(), namespace, service, env))
		case alertTemplateKinds[kind]:
			http.Error(w, `{"error":"format=prometheusrule is only available for new-exceptions"}`, http.StatusBadRequest)
		default:
			// An unknown kind is a 404 regardless of ?format — the format
			// param must not turn a typo'd kind into a different error.
			http.Error(w, `{"error":"unknown alert template kind"}`, http.StatusNotFound)
		}
		return
	}

	if !alertTemplateKinds[req.PathValue("kind")] {
		http.Error(w, `{"error":"unknown alert template kind"}`, http.StatusNotFound)
		return
	}
	if namespace == "" || env == "" || strings.Contains(q.Get("environment"), ",") {
		http.Error(w, `{"error":"select a team and exactly one environment to route Grafana alerts"}`, http.StatusBadRequest)
		return
	}
	if routingEnv, ok := a.settings.AlertRoutingEnvironments[env]; ok && routingEnv == "" {
		http.Error(w, `{"error":"alert routing environment is empty"}`, http.StatusServiceUnavailable)
		return
	}

	var defaults ruleFormDefaults

	switch req.PathValue("kind") {
	case "error-rate":
		uid := a.settings.MetricsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"metrics datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		defaults = a.errorRateDefaults(a.requestContext(req), namespace, service, env, uid)

	case "exception-spike":
		if len(hashes) == 0 {
			http.Error(w, `{"error":"missing or invalid hash"}`, http.StatusBadRequest)
			return
		}
		uid := a.settings.LogsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"logs datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		defaults = a.exceptionSpikeDefaults(namespace, service, env, fingerprint, hashes, uid)

	case "web-vitals":
		uid := a.settings.MetricsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"metrics datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		defaults = a.webVitalsDefaults(namespace, service, env, uid)

	case "crash-loop-back-off", "custom":
		uid := a.settings.MetricsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"metrics datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		if req.PathValue("kind") == "custom" {
			defaults = a.customAlertDefaults(namespace, service, env, uid)
		} else {
			defaults = a.crashLoopBackOffDefaults(namespace, service, env, uid)
		}

	case "new-exceptions":
		uid := a.settings.MetricsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"metrics datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		defaults = a.newExceptionsDefaults(namespace, service, env, uid)

	case "slo-burn-rate":
		window := q.Get("window")
		if window == "" {
			window = "fast"
		}
		if window != "fast" && window != "slow" {
			http.Error(w, `{"error":"window must be fast or slow"}`, http.StatusBadRequest)
			return
		}
		uid := a.settings.MetricsDataSource.Resolve(env).UID
		if uid == "" {
			http.Error(w, `{"error":"metrics datasource not configured"}`, http.StatusServiceUnavailable)
			return
		}
		defaults = a.sloBurnRateDefaults(a.requestContext(req), namespace, service, env, uid, parseSloTarget(q.Get("slo")), window)

	default:
		http.Error(w, `{"error":"unknown alert template kind"}`, http.StatusNotFound)
		return
	}

	folder, err := a.teamAlertFolder(req, namespace)
	if err != nil {
		log.DefaultLogger.Warn("Unable to preselect alert team folder",
			"team", sanitizeLogValue(namespace), "error", sanitizeLogValue(err.Error()))
	}
	defaults.Folder = folder

	// Version guard (#77): key the emitted RuleFormValues shape to the running
	// Grafana major. Only one shape ships today, so this is the branch point,
	// not yet a branch — see selectRuleFormValuesSchema.
	//
	//nolint:gocritic // Deliberate single-case switch: the version-branch seam
	// where future Grafana majors add their RuleFormValues shape (#77).
	switch selectRuleFormValuesSchema(grafanaMajorVersion(req.Context())) {
	case ruleFormValuesV1:
		// Current shape — `defaults` is already built for it above.
	}

	data, err := json.Marshal(defaults)
	if err != nil {
		http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
		return
	}

	writeJSON(w, alertTemplateResponse{
		URL:      "/alerting/new?defaults=" + url.QueryEscape(string(data)),
		Defaults: defaults,
	})
}

func (a *App) teamAlertFolder(req *http.Request, namespace string) (*alertFolder, error) {
	if a.grafanaURL == "" {
		return nil, nil
	}

	const searchLimit = 1000
	params := url.Values{
		"type":  {"dash-folder"},
		"query": {namespace},
		"limit": {strconv.Itoa(searchLimit)},
	}
	body, err := a.proxyGET(req.Context(), req.Header, a.resolveServiceToken(req.Context()),
		a.grafanaURL+"/api/search?"+params.Encode())
	if err != nil {
		return nil, fmt.Errorf("search Grafana folders: %w", err)
	}

	var results []struct {
		Title string `json:"title"`
		UID   string `json:"uid"`
		Type  string `json:"type"`
	}
	if err := json.Unmarshal(body, &results); err != nil {
		return nil, fmt.Errorf("decode Grafana folder search: %w", err)
	}
	if len(results) >= searchLimit {
		return nil, fmt.Errorf("grafana folder search reached the %d-result limit", searchLimit)
	}

	var match *alertFolder
	for _, result := range results {
		if result.Type != "dash-folder" || result.UID == "" || result.Title != namespace {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple Grafana folders match team %q", namespace)
		}
		match = &alertFolder{Title: result.Title, UID: result.UID}
	}
	return match, nil
}

// errorRateDefaults builds a Mimir error-ratio rule using the detected
// spanmetrics calls metric name (never the hardcoded default when a pipeline
// emits e.g. traces_span_metrics_calls_total).
func (a *App) errorRateDefaults(ctx context.Context, namespace, service, env, dsUID string) ruleFormDefaults {
	labels := a.otelCfg.Labels
	calls := a.callsMetric(ctx)

	base := []string{fmt.Sprintf(`%s="%s"`, labels.ServiceName, service)}
	if namespace != "" {
		base = append(base, fmt.Sprintf(`%s="%s"`, labels.ServiceNamespace, namespace))
	}
	if m := envMatcher(labels.DeploymentEnv, env); m != "" {
		base = append(base, m)
	}
	errSel := strings.Join(append(append([]string{}, base...),
		fmt.Sprintf(`%s="%s"`, labels.StatusCode, a.otelCfg.StatusCodes.Error)), ", ")
	allSel := strings.Join(base, ", ")

	expr := fmt.Sprintf(`sum(rate(%s{%s}[5m])) / sum(rate(%s{%s}[5m]))`, calls, errSel, calls, allSel)

	return ruleFormDefaults{
		Type:        "grafana",
		Name:        fmt.Sprintf("Error rate above 5%% – %s%s", service, envSuffix(env)),
		Condition:   "C",
		EvaluateFor: "5m",
		Queries:     append([]alertQuery{dataQuery(dsUID, expr)}, expressionQueries(errorRateThreshold)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: fmt.Sprintf("More than 5%% of requests to %s are failing (5m window)", service)},
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "", "", "")},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "warning"),
	}
}

// exceptionSpikeDefaults builds a Loki count_over_time rule for one exception
// hash (line-filtered exactly like the ExceptionDrawer) or a fingerprint
// group's member hashes (regex form).
func (a *App) exceptionSpikeDefaults(namespace, service, env, fingerprint string, hashes []string, dsUID string) ruleFormDefaults {
	fl := a.otelCfg.FaroLoki

	sel := []string{
		fmt.Sprintf(`%s="%s"`, fl.ServiceName, service),
		fmt.Sprintf(`%s="%s"`, fl.Kind, fl.KindException),
	}
	if m := envMatcher(a.otelCfg.Labels.DeploymentEnv, env); m != "" {
		sel = append(sel, m)
	}
	stream := "{" + strings.Join(sel, ", ") + "}"

	// Line prefilters let Loki skip logfmt-parsing lines for other hashes —
	// same query shapes as the ExceptionDrawer occurrence fetch.
	var lineFilter, fieldFilter string
	if len(hashes) == 1 {
		lineFilter = fmt.Sprintf("|= `%s=%s`", fl.Hash, hashes[0])
		fieldFilter = fmt.Sprintf(`%s="%s"`, fl.Hash, hashes[0])
	} else {
		alt := strings.Join(hashes, "|")
		lineFilter = fmt.Sprintf("|~ `%s=(%s)`", fl.Hash, alt)
		fieldFilter = fmt.Sprintf(`%s=~"(%s)"`, fl.Hash, alt)
	}
	expr := fmt.Sprintf(`sum(count_over_time(%s %s | logfmt | %s [5m]))`, stream, lineFilter, fieldFilter)

	issueRef := fingerprint
	if issueRef == "" {
		issueRef = hashes[0]
	}

	return ruleFormDefaults{
		Type:        "grafana",
		Name:        fmt.Sprintf("Exception spike – %s (%s)", service, shortRef(issueRef)),
		Condition:   "C",
		EvaluateFor: "5m",
		Queries:     append([]alertQuery{dataQuery(dsUID, expr)}, expressionQueries(exceptionSpikeThreshold)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: fmt.Sprintf("Frontend exception %s in %s occurred more than %d times in 5m", shortRef(issueRef), service, int(exceptionSpikeThreshold))},
			// Deep link opens the ExceptionDrawer on the Issues tab (#69 P10,
			// docs/url-contract.md): issueId for fingerprint groups (#62),
			// exceptionHash as legacy fallback — both resolve there too.
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "issues", fingerprint, hashes[0])},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "warning"),
	}
}

func (a *App) customAlertDefaults(namespace, service, env, dsUID string) ruleFormDefaults {
	return ruleFormDefaults{
		Type:        "grafana",
		Name:        "",
		Condition:   "C",
		EvaluateFor: "5m",
		Queries:     append([]alertQuery{dataQuery(dsUID, "")}, expressionQueries(0)...),
		Annotations: []alertKeyValue{
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "", "", "")},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "warning"),
	}
}

func (a *App) crashLoopBackOffDefaults(namespace, service, env, dsUID string) ruleFormDefaults {
	expr := fmt.Sprintf(`max by (k8s_cluster_name, namespace, pod, container) (
  kube_pod_container_status_waiting_reason{
    k8s_cluster_name="%s",
    namespace="%s",
    reason="CrashLoopBackOff"
  }
)`, env, namespace)
	query := dataQuery(dsUID, expr)
	query.Model["instant"] = true
	query.Model["range"] = false

	return ruleFormDefaults{
		Type:         "grafana",
		Name:         fmt.Sprintf("CrashLoopBackOff – %s%s", namespace, envSuffix(env)),
		Condition:    "C",
		EvaluateFor:  "5m",
		NoDataState:  "OK",
		ExecErrState: "Error",
		Queries:      append([]alertQuery{query}, expressionQueries(0)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: "Container {{ $labels.container }} in pod {{ $labels.pod }} has been in CrashLoopBackOff for 5 minutes"},
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "", "", "")},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "warning"),
	}
}

// webVitalsDefaults builds a Mimir LCP p75 rule over the Alloy-exported Faro
// Web Vitals histogram (Google CWV "poor" boundary).
func (a *App) webVitalsDefaults(namespace, service, env, dsUID string) ruleFormDefaults {
	h := a.otelCfg.AlloyHistogramMetrics
	metric := h.LCP + "_bucket"

	sel := []string{fmt.Sprintf(`%s="%s"`, h.AppLabel, service)}
	if m := envMatcher(h.EnvLabel, env); m != "" {
		sel = append(sel, m)
	}
	expr := fmt.Sprintf(`histogram_quantile(0.75, sum by (%s) (rate(%s{%s}[15m])))`,
		a.otelCfg.Labels.Le, metric, strings.Join(sel, ", "))

	return ruleFormDefaults{
		Type:        "grafana",
		Name:        fmt.Sprintf("LCP p75 above 2.5s – %s%s", service, envSuffix(env)),
		Condition:   "C",
		EvaluateFor: "5m",
		Queries:     append([]alertQuery{dataQuery(dsUID, expr)}, expressionQueries(lcpP75ThresholdMs)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: fmt.Sprintf("Largest Contentful Paint p75 for %s is above %dms (Core Web Vitals \"poor\")", service, lcpP75ThresholdMs)},
			// A UX-health alert, not an issue — stays on the Frontend tab (#69 P10).
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "frontend", "", "")},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "info"),
	}
}

func (a *App) newExceptionsDefaults(namespace, service, env, dsUID string) ruleFormDefaults {
	sel := fmt.Sprintf(`%s="%s", %s="%s", %s="%s"`,
		recordedNamespaceLabel, namespace, recordedServiceNameLabel, service, recordedClusterLabel, env)
	by := fmt.Sprintf("%s, %s, %s, %s",
		recordedNamespaceLabel, recordedServiceNameLabel, recordedClusterLabel, recordedHashLabel)
	query := dataQuery(dsUID, newExceptionsExpr(sel, by))
	query.Model["instant"] = true
	query.Model["range"] = false

	return ruleFormDefaults{
		Type:         "grafana",
		Name:         fmt.Sprintf("New frontend exceptions – %s%s", service, envSuffix(env)),
		Condition:    "C",
		EvaluateFor:  "5m",
		NoDataState:  "OK",
		ExecErrState: "Error",
		Queries:      append([]alertQuery{query}, expressionQueries(0)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: fmt.Sprintf(
				"Frontend exception {{ $labels.hash }} in %s was not seen in the previous 7 days (approximate stateless detection: "+
					"issues older than the 7d lookback re-fire as new, and resolved-issue regressions do not fire)", service)},
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "issues", "", "{{ $labels.hash }}")},
		},
		Labels: templateLabels(namespace, service, a.alertRoutingEnvironment(env), "info"),
	}
}

// The Mimir recording rule the Loki ruler already ships for APM
// (nais/helm-charts features/loki/values.yaml, group `apm-exception-sessions`):
// distinct sessions per exception hash, per minute.
//
// The label names are deliberately CONSTANTS and not the operator-tunable
// a.otelCfg.Labels values: they are baked into the recording rule's
// `count by(service_namespace,service_name,k8s_cluster_name,hash)` in helm-charts, so an
// otelCfg override would silently produce a selector matching no series at all
// — a rule that never fires and never errors. If helm-charts ever renames them,
// these change with it.
const (
	newExceptionSessionsMetric = "loki:apm:exception_sessions:count1m"
	recordedServiceNameLabel   = "service_name"
	recordedNamespaceLabel     = "service_namespace"
	recordedClusterLabel       = "k8s_cluster_name"
	recordedHashLabel          = "hash"

	// namespacePlaceholder goes in BOTH the manifest metadata and the PromQL
	// selector when the caller has no namespace: dropping the selector matcher
	// instead would fire the rule on every team's identically-named service.
	namespacePlaceholder = "REPLACE-WITH-YOUR-NAMESPACE"

	// grafanaURLPlaceholder is the fallback when Grafana did not tell the
	// plugin its external URL (GF_APP_URL / the plugin config's app URL). A
	// host-relative link is useless in Slack, so emit something obviously
	// broken rather than something subtly broken.
	grafanaURLPlaceholder = "https://REPLACE-WITH-YOUR-GRAFANA"
)

func newExceptionsExpr(selector, groupBy string) string {
	return fmt.Sprintf(`sum by (%[1]s) (
  sum_over_time(%[2]s{%[3]s}[30m])
)
unless on (%[1]s)
sum by (%[1]s) (
  count_over_time(%[2]s{%[3]s}[7d] offset 30m)
)`, groupBy, newExceptionSessionsMetric, selector)
}

// newExceptionsPrometheusRule renders the same "not seen in the previous 7
// days" detection as newExceptionsDefaults, but as a PrometheusRule manifest a
// team can commit next to their app (#123 Phase 1) — so a new issue reaches
// their Slack channel through the alerting they already run, with no Slack
// credential in this plugin.
//
// FARO/BROWSER-ONLY, same as the Grafana variant. The recording rule filters
// `session_id!=""`, which only frontend (Faro) exceptions carry — a backend-only
// app gets a syntactically valid rule that can never fire. The manifest says so
// in its header comment, and the UI labels the section.
//
// Reading the recording rule does NOT buy a longer baseline: Loki retention
// (90d) is longer than Mimir's (30d), so the 7d lookback is comfortably covered
// either way. What it buys is that a PrometheusRule can live in the team's repo
// and route through the alerting they already run.
//
// The `sum by (...)` on both sides is load-bearing, not cosmetic: the ruler
// attaches its own external labels (cluster, etc.) to the recorded series, and
// `unless` only matches series with identical label sets.
//
// Same stateless caveats as the Grafana variant: an exception last seen just
// beyond the lookback re-fires as new, and a regression on a *resolved* issue
// does not fire at all (that needs triage state — #57 Phase 2).
func (a *App) newExceptionsPrometheusRule(ctx context.Context, namespace, service, env string) string {
	// The manifest always names a namespace, in the metadata AND in the
	// selector, so replacing the placeholder once fixes both.
	ns := namespace
	if ns == "" {
		ns = namespacePlaceholder
	}

	sel := fmt.Sprintf(`%s="%s", %s="%s"`, recordedNamespaceLabel, ns, recordedServiceNameLabel, service)
	by := fmt.Sprintf("%s, %s, %s", recordedNamespaceLabel, recordedServiceNameLabel, recordedHashLabel)
	hashAction := "{{ $labels." + recordedHashLabel + " }}"

	return fmt.Sprintf(`# Alerts when a frontend exception appears in %[1]q that was not seen in the
# previous 7 days, and routes it to your team's existing alert receiver.
#
# REQUIRES FRONTEND (FARO) TELEMETRY. The recording rule this reads only counts
# exceptions carrying a session_id, which is a browser concept — a backend-only
# app gets a rule that never fires. Check that the series exists in your tenant
# before relying on this alert:
#
#   count(%[3]s{%[6]s})
#
# The environment is implied by WHERE you apply this: the recording rule is
# per-cluster, so apply it in the cluster you want watched.
#
# Generated by the nais APM plugin — https://github.com/nais/grafana-apm-app
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: %[2]q
  namespace: %[4]q
  labels:
    team: %[4]q
    app: %[1]q
spec:
  groups:
    - name: nais-apm-new-exceptions
      # 7d range vector — evaluate at the same 5m the Grafana variant ships.
      interval: 5m
      rules:
        - alert: NewException
          expr: |
            %[5]s
          for: 5m
          labels:
            namespace: %[4]q
            severity: warning
          annotations:
            summary: %[7]q
            message: %[8]q
            consequence: %[9]q
            action: %[10]q
            dashboard_url: %[11]q
`,
		service,
		k8sName("nais-apm-new-exceptions-"+service),
		newExceptionSessionsMetric,
		ns,
		strings.ReplaceAll(newExceptionsExpr(sel, by), "\n", "\n            "),
		sel,
		// summary is the grouped header — one line for the whole notification,
		// so it must NOT template a per-instance label (it would show one
		// arbitrary hash and imply the others do not exist).
		fmt.Sprintf("New frontend exception in %s not seen in the previous 7 days", service),
		// message renders per result, so the hash belongs here.
		fmt.Sprintf("Exception %s in %s was not seen in the previous 7 days", hashAction, service),
		"Users are hitting an error this service has not produced before — most likely a regression from a recent deploy.",
		"Open the issue in APM (dashboard_url), triage it, and resolve or ignore it so it stops alerting.",
		grafanaAbsoluteURL(ctx)+serviceDeepLink(namespace, service, env, "issues", "", hashAction),
	)
}

// grafanaAbsoluteURL returns Grafana's external base URL with no trailing
// slash. serviceDeepLink is host-relative, which is right for the four in-app
// callers (Grafana's own alert annotations render in the UI) but dead in a
// Slack message, so the manifest prefixes it with this.
//
// config.GrafanaConfigFromContext covers both sources: the app URL Grafana passes in
// the plugin context, falling back to the GF_APP_URL env var.
func grafanaAbsoluteURL(ctx context.Context) string {
	appURL, err := config.GrafanaConfigFromContext(ctx).AppURL()
	if err != nil || appURL == "" {
		return grafanaURLPlaceholder
	}
	return strings.TrimRight(appURL, "/")
}

// k8sName coerces a generated name into a DNS-1123 subdomain so `kubectl apply`
// does not reject the manifest. Service names are already DNS-safe in practice
// (they are k8s workload names), but the label sanitizer allows spaces, dots,
// colons and uppercase, so a hand-built URL could produce an invalid name.
func k8sName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, s)
	if len(s) > 253 {
		s = s[:253]
	}
	return strings.Trim(s, "-")
}

// sloBurnRateDefaults builds one Google-SRE multi-window multi-burn-rate rule
// on the RED error ratio from span metrics. `window` selects the tier:
//   - "fast": 14.4x burn over a 1h(long)/5m(short) window pair → page
//   - "slow": 6x burn over 6h(long)/30m(short) → ticket
//
// The query A value is the LONG-window burn rate (error ratio ÷ error budget,
// so it reads as a multiple of the budget), multiplied by a 0/1 gate that is 1
// only while the SHORT window also exceeds the same factor. Query C thresholds
// that value at the burn factor. So the rule fires iff BOTH windows exceed the
// factor — the multiwindow condition — while still returning a plain number (0
// when healthy, never NoData for a service with traffic), keeping the primary
// threshold in Grafana's C expression as the other templates do.
//
// The SLO target parameterises only the error-budget divisor (1-target); the
// factor lives in both the gate and the C threshold. `or vector(0)` on each
// error numerator makes a zero-error window read as 0 burn instead of an empty
// result (verified against live span metrics — a healthy busy service returns
// exactly 0, a burning one returns its long-window multiple).
func (a *App) sloBurnRateDefaults(ctx context.Context, namespace, service, env, dsUID string, slo float64, window string) ruleFormDefaults {
	labels := a.otelCfg.Labels
	calls := a.callsMetric(ctx)

	base := []string{fmt.Sprintf(`%s="%s"`, labels.ServiceName, service)}
	if namespace != "" {
		base = append(base, fmt.Sprintf(`%s="%s"`, labels.ServiceNamespace, namespace))
	}
	if m := envMatcher(labels.DeploymentEnv, env); m != "" {
		base = append(base, m)
	}
	errSel := strings.Join(append(append([]string{}, base...),
		fmt.Sprintf(`%s="%s"`, labels.StatusCode, a.otelCfg.StatusCodes.Error)), ", ")
	allSel := strings.Join(base, ", ")

	factor, longWin, shortWin, evalFor, tier := sloSlowBurnFactor, sloSlowLongWindow, sloSlowShortWin, sloSlowEvaluateFor, "Slow"
	if window == "fast" {
		factor, longWin, shortWin, evalFor, tier = sloFastBurnFactor, sloFastLongWindow, sloFastShortWin, sloFastEvaluateFor, "Fast"
	}

	budget := formatBudget(slo)
	factorStr := strconv.FormatFloat(factor, 'g', -1, 64)

	longBurn := fmt.Sprintf(`%s / %s`, sloRatioExpr(calls, errSel, allSel, longWin), budget)
	shortBurn := fmt.Sprintf(`%s / %s`, sloRatioExpr(calls, errSel, allSel, shortWin), budget)
	expr := fmt.Sprintf(`%s * (%s >= bool %s)`, longBurn, shortBurn, factorStr)

	sloPct := formatSloPct(slo)

	return ruleFormDefaults{
		Type:        "grafana",
		Name:        fmt.Sprintf("%s burn (%sx) – SLO %s – %s%s", tier, factorStr, sloPct, service, envSuffix(env)),
		Condition:   "C",
		EvaluateFor: evalFor,
		Queries:     append([]alertQuery{dataQuery(dsUID, expr)}, expressionQueries(factor)...),
		Annotations: []alertKeyValue{
			{Key: "summary", Value: fmt.Sprintf(
				"%s error budget burn on %s: the %s error ratio is above %sx the %s SLO budget (confirmed over %s)",
				strings.ToLower(tier), service, longWin, factorStr, sloPct, shortWin)},
			{Key: "nais_apm_url", Value: serviceDeepLink(namespace, service, env, "", "", "")},
		},
		Labels: append(templateLabels(namespace, service, a.alertRoutingEnvironment(env), sloSeverity(window)),
			alertKeyValue{Key: "slo", Value: sloPct},
		),
	}
}

// sloRatioExpr renders `(sum(rate(err[w])) or vector(0)) / sum(rate(all[w]))`.
// The `or vector(0)` makes a zero-error window a real 0 rather than an empty
// vector (which would otherwise collapse the whole burn expression to NoData).
func sloRatioExpr(calls, errSel, allSel, window string) string {
	return fmt.Sprintf(`(sum(rate(%s{%s}[%s])) or vector(0)) / sum(rate(%s{%s}[%s]))`,
		calls, errSel, window, calls, allSel, window)
}

// parseSloTarget parses the `slo` query param (a fraction like 0.999),
// clamping to a sane range and falling back to the 99.9% default.
func parseSloTarget(raw string) float64 {
	if raw == "" {
		return sloDefaultTarget
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < sloMinTarget || v > sloMaxTarget {
		return sloDefaultTarget
	}
	return v
}

// formatBudget renders the error budget (1 - target) as a clean decimal string,
// rounding away float subtraction noise (1-0.999 → "0.001", not
// "0.0010000000000000009").
func formatBudget(slo float64) string {
	budget := math.Round((1-slo)*1e9) / 1e9
	return strconv.FormatFloat(budget, 'g', -1, 64)
}

// formatSloPct renders the target as a percentage for names/labels ("99.9%").
func formatSloPct(slo float64) string {
	pct := math.Round(slo*1e7) / 1e5
	return strconv.FormatFloat(pct, 'g', -1, 64) + "%"
}

// sloSeverity maps the burn tier to a routing severity label.
func sloSeverity(window string) string {
	if window == "fast" {
		return "critical"
	}
	return "warning"
}

// dataQuery builds the refId A data query against a real datasource.
func dataQuery(dsUID, expr string) alertQuery {
	return alertQuery{
		RefID:             "A",
		QueryType:         "",
		RelativeTimeRange: &alertRelativeTimeRange{From: 600, To: 0},
		DatasourceUID:     dsUID,
		Model: map[string]any{
			"refId": "A",
			"expr":  expr,
		},
	}
}

// expressionQueries builds the reduce (B) + threshold (C) expression pair,
// mirroring Grafana's getDefaultExpressions used by "New alert rule from panel".
func expressionQueries(threshold float64) []alertQuery {
	exprDS := map[string]any{"type": expressionDatasourceUID, "uid": expressionDatasourceUID}
	return []alertQuery{
		{
			RefID:         "B",
			QueryType:     "",
			DatasourceUID: expressionDatasourceUID,
			Model: map[string]any{
				"refId":      "B",
				"type":       "reduce",
				"datasource": exprDS,
				"expression": "A",
				"reducer":    "last",
			},
		},
		{
			RefID:         "C",
			QueryType:     "",
			DatasourceUID: expressionDatasourceUID,
			Model: map[string]any{
				"refId":      "C",
				"type":       "threshold",
				"datasource": exprDS,
				"expression": "B",
				"conditions": []map[string]any{
					{
						"type":      "query",
						"evaluator": map[string]any{"params": []float64{threshold}, "type": "gt"},
						"operator":  map[string]any{"type": "and"},
						"query":     map[string]any{"params": []string{"C"}},
						"reducer":   map[string]any{"params": []string{}, "type": "last"},
					},
				},
			},
		},
	}
}

func (a *App) alertRoutingEnvironment(env string) string {
	if routingEnv, ok := a.settings.AlertRoutingEnvironments[env]; ok {
		return routingEnv
	}
	return env
}

// templateLabels are attached to every created rule so teams can route and
// audit plugin-suggested rules (`source=nais-apm`).
func templateLabels(namespace, service, env, severity string) []alertKeyValue {
	labels := make([]alertKeyValue, 0, 6)
	labels = append(labels,
		alertKeyValue{Key: "namespace", Value: namespace},
		alertKeyValue{Key: "team", Value: namespace},
		alertKeyValue{Key: "env", Value: env},
	)
	labels = append(labels,
		alertKeyValue{Key: "service", Value: service},
		alertKeyValue{Key: "source", Value: "nais-apm"},
		alertKeyValue{Key: "severity", Value: severity},
	)
	return labels
}

// serviceDeepLink builds the stable plugin URL for alert annotations
// (docs/url-contract.md). fingerprint wins over hash when both are set.
func serviceDeepLink(namespace, service, env, tab, fingerprint, hash string) string {
	ns := namespace
	if ns == "" {
		ns = "_"
	}
	link := fmt.Sprintf("%s/services/%s/%s", pluginBasePath, url.PathEscape(ns), url.PathEscape(service))

	params := url.Values{}
	if tab != "" {
		params.Set("tab", tab)
	}
	if env != "" {
		params.Set("environment", env)
	}
	if fingerprint != "" {
		params.Set("issueId", fingerprint)
	} else if hash != "" {
		params.Set("exceptionHash", hash)
	}
	if enc := params.Encode(); enc != "" {
		link += "?" + unescapeAlertTemplateAction.Replace(enc)
	}
	return link
}

// unescapeAlertTemplateAction restores a Go-template action that url.Values
// percent-escaped. Callers pass `{{ $labels.hash }}` as a param value so the
// alerting engine expands it per firing instance — but `%7B%7B+%24labels...`
// is not a template action, so it would ship to Slack verbatim and open a
// drawer for a hash that does not exist. Only the action delimiters (with the
// `+` Encode wrote for the spaces inside them) and `$` are unescaped; every
// other character stays properly encoded.
var unescapeAlertTemplateAction = strings.NewReplacer(
	"%7B%7B+", "{{ ",
	"+%7D%7D", " }}",
	"%24", "$",
)

// parseAlertHashes splits a comma-separated hash list, dropping anything that
// is not purely alphanumeric (hashes are hex; this also makes them safe in
// LogQL regex alternations without escaping).
func parseAlertHashes(raw string) []string {
	if raw == "" {
		return nil
	}
	var hashes []string
	for _, part := range strings.Split(raw, ",") {
		h := strings.TrimSpace(part)
		if h != "" && alertHashPattern.MatchString(h) {
			hashes = append(hashes, h)
		}
	}
	return hashes
}

// envSuffix renders " (env)" for rule names, or "" when no environment filter.
func envSuffix(env string) string {
	if env == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", env)
}

// shortRef truncates long fingerprints/hashes for rule names and summaries.
func shortRef(ref string) string {
	const maxLen = 20
	if len(ref) <= maxLen {
		return ref
	}
	return ref[:maxLen] + "…"
}
