package certificates

import (
	"context"
	"crypto/x509"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/keypolicy"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/result"
)

const Route = "certificates"

// ready, renewal and expiry are certificate_monitor.py's /renewals rules;
// issuer and request are new detail.
var dimensions = []string{dimensionReady, "renewal", "expiry", "issuer", "request"}

// dimensionKey is added when a key policy is configured.
const dimensionKey = "key"

type Sample struct {
	Certificates   []Certificate
	Requests       []CertificateRequest
	Issuers        []Issuer
	ClusterIssuers []Issuer
}

type Collector interface {
	Collect(ctx context.Context) (Sample, error)
}

// API lists certificates, CertificateRequests, Issuers and ClusterIssuers
// cluster-wide (CSRs and public certificates only; no Secrets).
type API struct{ Client *kube.Client }

func (a API) Collect(ctx context.Context) (Sample, error) {
	var s Sample
	var err error
	if s.Certificates, err = ListCertificates(ctx, a.Client); err != nil {
		return Sample{}, err
	}
	if s.Requests, err = kube.List[CertificateRequest](
		ctx,
		a.Client,
		"/apis/cert-manager.io/v1/certificaterequests",
		"",
	); err != nil {
		return Sample{}, err
	}
	if s.Issuers, err = kube.List[Issuer](
		ctx,
		a.Client,
		"/apis/cert-manager.io/v1/issuers",
		"",
	); err != nil {
		return Sample{}, err
	}
	if s.ClusterIssuers, err = kube.List[Issuer](
		ctx,
		a.Client,
		"/apis/cert-manager.io/v1/clusterissuers",
		"",
	); err != nil {
		return Sample{}, err
	}
	return s, nil
}

// Renewals reports every certificate not issued by an excluded issuer (the
// shared CA issuer has its own pki profile).
type Renewals struct {
	config config.Certificates
	api    Collector
	keys   KeyRecorder

	// When each listed key was last written. The runner serializes
	// collection calls.
	recorded map[string]time.Time
}

// NewRenewals returns the certificates check. A non-nil keys records every
// cert-manager public key for the ct check.
func NewRenewals(c config.Certificates, api Collector, keys KeyRecorder) *Renewals {
	return &Renewals{config: c, api: api, keys: keys, recorded: map[string]time.Time{}}
}

func (r *Renewals) Name() string { return "certificates" }

func (r *Renewals) Describe() []result.Collection {
	collection := result.Collection{Route: Route, Check: "certificate", Dimensions: r.dimensions()}
	for _, expected := range r.config.Expected {
		collection.Items = append(collection.Items, result.Item{Target: expected.Key()})
	}
	return []result.Collection{collection}
}

func (r *Renewals) Collect(
	ctx context.Context,
	clock func() time.Time,
) ([]result.Collection, error) {
	sample, err := r.api.Collect(ctx)
	if err != nil {
		return nil, err
	}
	// Evaluate after reading: objects updated during the read are not "future".
	now := clock()
	r.recordKeys(ctx, sample.Requests, now)
	return []result.Collection{r.Evaluate(sample, now)}, nil
}

func (r *Renewals) Evaluate(s Sample, now time.Time) result.Collection {
	excluded := map[string]bool{}
	for _, name := range r.config.ExcludeIssuers {
		excluded[name] = true
	}
	issuers := map[string]Issuer{}
	for _, issuer := range s.Issuers {
		issuers["Issuer/"+issuer.Metadata.Namespace+"/"+issuer.Metadata.Name] = issuer
	}
	for _, issuer := range s.ClusterIssuers {
		issuers["ClusterIssuer//"+issuer.Metadata.Name] = issuer
	}
	collection := result.Collection{Route: Route, Check: "certificate", Dimensions: r.dimensions()}
	present := map[string]bool{}
	expectedKeys := map[string]bool{}
	for _, expected := range r.config.Expected {
		expectedKeys[expected.Key()] = true
	}
	for _, cert := range s.Certificates {
		present[cert.key()] = true
		// An explicitly expected certificate is reported even under an
		// excluded issuer.
		if excluded[cert.Spec.IssuerRef.Name] && !expectedKeys[cert.key()] {
			continue
		}
		collection.Items = append(collection.Items, r.certificate(cert, s.Requests, issuers, now))
	}
	var missing []string
	for _, expected := range r.config.Expected {
		if !present[expected.Key()] {
			missing = append(missing, expected.Key())
			results := map[string]string{dimensionReady: result.Reason("missing")}
			for _, dim := range r.dimensions()[1:] {
				results[dim] = result.NA
			}
			collection.Items = append(
				collection.Items,
				result.Item{Target: expected.Key(), Results: results, Values: map[string]any{}},
			)
		}
	}
	sort.Slice(
		collection.Items,
		func(i, j int) bool { return collection.Items[i].Target < collection.Items[j].Target },
	)
	collection.Results = map[string]string{"inventory": result.Inventory(missing, nil)}
	return collection
}

// dimensions is the collection's dimension list for this configuration.
func (r *Renewals) dimensions() []string {
	if r.config.KeyPolicy == "" {
		return dimensions
	}
	return append(slices.Clone(dimensions), dimensionKey)
}

// renewalResult maps a renewal time to the renewal dimension result.
// The formatted time is empty when the time cannot be parsed.
func (r *Renewals) renewalResult(raw string, now time.Time) (string, string) {
	renewal, err := kube.ParseTime(raw)
	if err != nil {
		return result.Reason("invalid_timestamp"), ""
	}
	if now.Sub(renewal) > time.Duration(r.config.RenewalOverdueSeconds)*time.Second {
		return result.Reason(
			"overdue",
			result.Labeled("since", result.Dur(now.Sub(renewal).Seconds())),
		), ""
	}
	return result.OK, renewal.Format(time.RFC3339)
}

// expiryResult maps a NotAfter time to the expiry dimension result.
func (r *Renewals) expiryResult(raw, issuer string, now time.Time) (string, string, float64) {
	days := r.config.ExpiryDays
	if override, ok := r.config.IssuerExpiryDays[issuer]; ok {
		days = override
	}
	notAfter, err := kube.ParseTime(raw)
	if err != nil {
		return result.Reason("invalid_timestamp"), "", 0
	}
	switch {
	case notAfter.Sub(now) <= 0:
		return result.Reason(
				"expired",
			), notAfter.Format(
				time.RFC3339,
			), notAfter.Sub(now).
				Hours() /
				24
	case notAfter.Sub(now) <= time.Duration(days)*day:
		return result.Reason(
			"expires_soon",
			result.Labeled("left", result.Days(notAfter.Sub(now).Hours()/24)),
		), notAfter.Format(time.RFC3339), notAfter.Sub(now).Hours() / 24
	default:
		return result.OK, notAfter.Format(time.RFC3339), notAfter.Sub(now).Hours() / 24
	}
}

func (r *Renewals) certificate(
	cert Certificate,
	requests []CertificateRequest,
	issuers map[string]Issuer,
	now time.Time,
) result.Item {
	status := cert.status()
	results := map[string]string{
		dimensionReady: result.OK,
		"renewal":      result.NA,
		"expiry":       result.NA,
	}
	values := map[string]any{"issuer": result.SafeName(cert.Spec.IssuerRef.Name)}
	if status.Revision != nil {
		values["revision"] = *status.Revision
	}
	// Not ready for longer than the grace period; the transition defaults to
	// the certificate's creation, as in certificate_monitor.py.
	ready, found := kube.FindCondition(status.Conditions, "Ready")
	values[dimensionReady] = found && ready.Status == conditionTrue
	if !found || ready.Status != conditionTrue {
		transition := ready.LastTransitionTime
		if transition == "" {
			transition = cert.Metadata.CreationTimestamp
		}
		since, err := kube.ParseTime(transition)
		age := now.Sub(since)
		switch {
		case err != nil || age < 0:
			results[dimensionReady] = result.Reason("not_ready")
		case age > time.Duration(r.config.NotReadySeconds)*time.Second:
			results[dimensionReady] = result.Reason(
				"not_ready",
				result.Labeled("for", result.Dur(age.Seconds())),
			)
		}
	}
	if status.RenewalTime != nil && *status.RenewalTime != "" {
		results["renewal"], values["renewalTime"] = r.renewalResult(*status.RenewalTime, now)
	}
	if status.NotAfter != nil && *status.NotAfter != "" {
		results["expiry"], values["notAfter"], values["daysRemaining"] = r.expiryResult(
			*status.NotAfter,
			cert.Spec.IssuerRef.Name,
			now,
		)
	}
	results["issuer"] = issuerResult(cert, issuers)
	latest, revision := latestRequest(cert, requests)
	results["request"] = requestResult(latest, revision)
	if r.config.KeyPolicy != "" {
		results[dimensionKey] = r.keyResult(cert, latest)
	}
	return result.Item{
		Target: cert.key(), Results: result.Set(r.dimensions(), results), Values: values,
	}
}

// keyResult judges the key of the latest request's issued certificate. A
// certificate not issued yet, or listed as an exception, is n/a.
func (r *Renewals) keyResult(cert Certificate, latest *CertificateRequest) string {
	for _, exception := range r.config.KeyExceptions {
		if exception.Key() == cert.key() {
			return result.NA
		}
	}
	if latest == nil {
		return result.NA
	}
	der := decodePEM(latest.Status.Certificate, "CERTIFICATE")
	if der == nil {
		return result.NA
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return result.Reason("unparsable")
	}
	if !keypolicy.Meets(leaf) {
		return result.Reason("weak_key")
	}
	return result.OK
}

func issuerResult(cert Certificate, issuers map[string]Issuer) string {
	ref := cert.Spec.IssuerRef
	if ref.Group != "" && ref.Group != "cert-manager.io" {
		// External issuers have their own readiness API.
		return result.NA
	}
	key := "Issuer/" + cert.Metadata.Namespace + "/" + ref.Name
	if ref.Kind == "ClusterIssuer" {
		key = "ClusterIssuer//" + ref.Name
	} else if ref.Kind != "" && ref.Kind != "Issuer" {
		return result.NA
	}
	issuer, ok := issuers[key]
	if !ok {
		return result.Reason("missing", result.Name(ref.Name))
	}
	if !kube.ConditionTrue(issuer.Status.Conditions, "Ready") {
		return result.Reason("not_ready", result.Name(ref.Name))
	}
	return result.OK
}

// latestRequest returns the CertificateRequest with the highest revision
// controlled by the certificate, and that revision.
func latestRequest(cert Certificate, requests []CertificateRequest) (*CertificateRequest, int64) {
	var latest *CertificateRequest
	latestRevision := int64(-1)
	for i := range requests {
		request := &requests[i]
		if request.Metadata.Namespace != cert.Metadata.Namespace ||
			!kube.OwnedBy(request.Metadata, "Certificate", cert.Metadata.UID) {
			continue
		}
		revision, err := strconv.ParseInt(
			request.Metadata.Annotations["cert-manager.io/certificate-revision"],
			10,
			64,
		)
		if err != nil {
			revision = 0
		}
		if revision > latestRevision {
			latest, latestRevision = request, revision
		}
	}
	return latest, latestRevision
}

// requestResult inspects the latest CertificateRequest.
func requestResult(latest *CertificateRequest, latestRevision int64) string {
	if latest == nil {
		return result.NA
	}
	conditions := latest.Status.Conditions
	switch {
	case kube.ConditionTrue(conditions, "Denied"):
		return result.Reason("denied", result.Labeled("revision", result.Int(latestRevision)))
	case kube.ConditionTrue(conditions, "InvalidRequest"):
		return result.Reason("invalid", result.Labeled("revision", result.Int(latestRevision)))
	}
	if ready, ok := kube.FindCondition(
		conditions,
		"Ready",
	); ok && ready.Status == "False" &&
		ready.Reason == "Failed" {
		return result.Reason("failed", result.Labeled("revision", result.Int(latestRevision)))
	}
	return result.OK
}
