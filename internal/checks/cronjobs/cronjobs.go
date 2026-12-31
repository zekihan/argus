// Package cronjobs generalises the dmarc and mailvault freshness monitors
// (freshness.py, sync-freshness.py) to any CronJob, with run history detail.
package cronjobs

import (
	"context"
	"sort"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/result"
)

const Route = "cronjobs"

// Parity dimensions first: schedule and last_success are what the Python
// monitors checked. Last_run, active and failures are new detail.
var dimensions = []string{"schedule", "last_success", "last_run", "active", "failures"}

type CronJob struct {
	Metadata kube.Metadata `json:"metadata"`
	Spec     struct {
		Suspend                *bool `json:"suspend"`
		FailedJobsHistoryLimit *int  `json:"failedJobsHistoryLimit"`
	} `json:"spec"`
	Status struct {
		LastSuccessfulTime *string `json:"lastSuccessfulTime"`
		LastScheduleTime   string  `json:"lastScheduleTime"`
	} `json:"status"`
}

type Job struct {
	Metadata kube.Metadata `json:"metadata"`
	Spec     struct {
		Suspend bool `json:"suspend"`
	} `json:"spec"`
	Status struct {
		StartTime      string           `json:"startTime"`
		CompletionTime string           `json:"completionTime"`
		Conditions     []kube.Condition `json:"conditions"`
	} `json:"status"`
}

// Sample is every CronJob and Job in the inventory namespaces.
type Sample struct {
	CronJobs []CronJob
	Jobs     []Job
}

type Collector interface {
	Collect(ctx context.Context) (Sample, error)
}

// API lists CronJobs and Jobs in each inventory namespace (namespace Roles only).
type API struct {
	Client     *kube.Client
	Namespaces []string
}

func (a API) Collect(ctx context.Context) (Sample, error) {
	var sample Sample
	for _, namespace := range a.Namespaces {
		crons, err := kube.List[CronJob](
			ctx,
			a.Client,
			"/apis/batch/v1/namespaces/"+namespace+"/cronjobs",
			"",
		)
		if err != nil {
			return Sample{}, err
		}
		jobs, err := kube.List[Job](
			ctx,
			a.Client,
			"/apis/batch/v1/namespaces/"+namespace+"/jobs",
			"",
		)
		if err != nil {
			return Sample{}, err
		}
		sample.CronJobs, sample.Jobs = append(
			sample.CronJobs,
			crons...), append(
			sample.Jobs,
			jobs...)
	}
	return sample, nil
}

// Namespaces lists the inventory namespaces in a stable order.
func Namespaces(c config.CronJobs) []string {
	seen := map[string]bool{}
	var out []string
	for _, item := range c.Items {
		if !seen[item.Namespace] {
			seen[item.Namespace] = true
			out = append(out, item.Namespace)
		}
	}
	sort.Strings(out)
	return out
}

type Check struct {
	config config.CronJobs
	api    Collector
}

func New(c config.CronJobs, api Collector) *Check { return &Check{config: c, api: api} }

func (c *Check) Name() string { return "cronjobs" }

func (c *Check) Describe() []result.Collection {
	collection := result.Collection{Route: Route, Check: "cronjob", Dimensions: dimensions}
	for _, item := range c.config.Items {
		collection.Items = append(collection.Items, result.Item{Target: item.Key()})
	}
	return []result.Collection{collection}
}

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	sample, err := c.api.Collect(ctx)
	if err != nil {
		return nil, err
	}
	// Evaluate after reading: objects updated during the read are not "future".
	now := clock()
	return []result.Collection{Evaluate(c.config, sample, now)}, nil
}

// LastSuccess is the parity rule from freshness.py: a success must be recorded,
// parse with a zone, and be between zero and maxAge seconds old.
func LastSuccess(value *string, now time.Time, maxAge int) (string, map[string]any) {
	values := map[string]any{"maxAgeSeconds": maxAge}
	if value == nil || *value == "" {
		return result.Reason("no_success"), values
	}
	completed, err := kube.ParseTime(*value)
	if err != nil {
		return result.Reason("invalid_timestamp"), values
	}
	age := now.Sub(completed).Seconds()
	values["lastSuccess"], values["ageSeconds"] = completed.Format(time.RFC3339), age
	switch {
	case age < 0:
		return result.Reason("future_timestamp", result.Labeled("in", result.Dur(age))), values
	case age > float64(maxAge):
		return result.Reason(
			"stale",
			result.Labeled("last", result.Dur(age)),
			result.Labeled("max", result.Dur(float64(maxAge))),
		), values
	}
	return result.OK, values
}

type run struct {
	job          Job
	at           time.Time
	done, failed bool
}

// Overlapping Jobs can finish in a different order from their creation.
// Keep creation order as a fallback for histories without terminal times.
func jobRun(job Job) run {
	failure, found := kube.FindCondition(job.Status.Conditions, "Failed")
	failed := found && failure.Status == "True"
	r := run{
		job:    job,
		failed: failed,
		done:   failed || kube.ConditionTrue(job.Status.Conditions, "Complete"),
	}
	if !r.done {
		return r
	}
	stamp := job.Status.CompletionTime
	if failed {
		stamp = failure.LastTransitionTime
	}
	if stamp == "" {
		stamp = job.Metadata.CreationTimestamp
	}
	if at, err := kube.ParseTime(stamp); err == nil {
		r.at = at
	}
	return r
}

func (r run) newer(other run) bool {
	// An undated failure cannot safely be put behind a success.
	unknown, otherUnknown := r.failed && r.at.IsZero(), other.failed && other.at.IsZero()
	if unknown != otherUnknown {
		return unknown
	}
	if r.at.Equal(other.at) {
		return r.failed && !other.failed
	}
	return r.at.After(other.at)
}

func Evaluate(c config.CronJobs, sample Sample, now time.Time) result.Collection {
	collection := result.Collection{Route: Route, Check: "cronjob", Dimensions: dimensions}
	crons := map[string]CronJob{}
	for _, cron := range sample.CronJobs {
		crons[cron.Metadata.Namespace+"/"+cron.Metadata.Name] = cron
	}
	var missing []string
	for _, item := range c.Items {
		cron, found := crons[item.Key()]
		if !found {
			missing = append(missing, item.Key())
			collection.Items = append(collection.Items, result.Item{
				Target: item.Key(), Values: map[string]any{},
				Results: result.Set(dimensions, map[string]string{
					"schedule": result.Reason("missing"), "last_success": result.Reason("unknown"),
					"last_run": result.NA, "active": result.NA, "failures": result.NA,
				}),
			})
			continue
		}
		results := map[string]string{"schedule": result.OK}
		suspended := cron.Spec.Suspend != nil && *cron.Spec.Suspend
		if suspended {
			results["schedule"] = result.Reason("suspended")
		}
		var values map[string]any
		results["last_success"], values = LastSuccess(
			cron.Status.LastSuccessfulTime,
			now,
			item.MaxAgeSeconds,
		)
		values["suspended"] = suspended
		values["maxRunSeconds"] = item.MaxRunSeconds
		if cron.Status.LastScheduleTime != "" {
			if t, err := kube.ParseTime(cron.Status.LastScheduleTime); err == nil {
				values["lastSchedule"] = t.Format(time.RFC3339)
			}
		}
		var jobs []run
		for _, job := range sample.Jobs {
			if job.Metadata.Namespace == cron.Metadata.Namespace &&
				kube.OwnedBy(job.Metadata, "CronJob", cron.Metadata.UID) {
				jobs = append(jobs, jobRun(job))
			}
		}
		sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].newer(jobs[j]) })
		evaluateRuns(jobs, cron.Status.LastSuccessfulTime, item, now, results, values)
		// Kubernetes keeps one failed Job by default; when it cannot retain
		// enough failures to reach the threshold, failures cannot be judged.
		history := 1
		if cron.Spec.FailedJobsHistoryLimit != nil {
			history = *cron.Spec.FailedJobsHistoryLimit
		}
		values["failedJobsHistoryLimit"] = history
		if history <= item.MaxConsecutiveFailures {
			results["failures"] = result.NA
		}
		collection.Items = append(
			collection.Items,
			result.Item{
				Target:  item.Key(),
				Results: result.Set(dimensions, results),
				Values:  values,
			},
		)
	}
	collection.Results = map[string]string{"inventory": result.Inventory(missing, nil)}
	return collection
}

type runCounters struct {
	stuck, active, consecutive int
	counting, sawFinished      bool
}

// runStart resolves the run's effective start time.
func runStart(job Job, done bool) string {
	startTime := job.Status.StartTime
	if !done && startTime == "" && !kube.ConditionTrue(job.Status.Conditions, "Suspended") {
		// Count time waiting for the first start. A suspended Job can
		// also lack a start time, which is reset when it resumes.
		return job.Metadata.CreationTimestamp
	}
	return startTime
}

// noteActive records one active run.
func (c *runCounters) noteActive(
	job Job,
	start time.Time,
	startErr error,
	maxRun float64,
	now time.Time,
) {
	c.active++
	if !job.Spec.Suspend && startErr == nil && now.Sub(start).Seconds() > maxRun {
		c.stuck++
	}
}

// lastRunResult evaluates the latest finished run.
func lastRunResult(
	job Job,
	failed, superseded bool,
	start time.Time,
	startErr error,
	maxRun float64,
	results map[string]string,
	values map[string]any,
) {
	switch {
	case superseded:
		// The latest run succeeded; its Job is gone.
		values["lastRun"] = "lastSuccessfulTime"
	case failed:
		results["last_run"] = result.Reason("failed")
	default:
		if end, err := kube.ParseTime(
			job.Status.CompletionTime,
		); err == nil && startErr == nil &&
			end.Sub(start).Seconds() > maxRun {
			results["last_run"] = result.Reason(
				"overran",
				result.Labeled("took", result.Dur(end.Sub(start).Seconds())),
				result.Labeled("max", result.Dur(maxRun)),
			)
		}
	}
}

// finishResults sets the last_run fallback from the CronJob's last success.
func (c *runCounters) finishResults(
	lastSuccess time.Time,
	results map[string]string,
	values map[string]any,
) {
	if !c.sawFinished && !lastSuccess.IsZero() {
		results["last_run"] = result.OK
		values["lastRun"] = "lastSuccessfulTime"
	}
}

// A pruned success still supersedes failures known to precede it.
func evaluateRuns(
	jobs []run,
	lastSuccessfulTime *string,
	item config.CronJob,
	now time.Time,
	results map[string]string,
	values map[string]any,
) {
	results["last_run"], results["active"], results["failures"] = result.NA, result.OK, result.OK
	var lastSuccess time.Time
	if lastSuccessfulTime != nil {
		if t, err := kube.ParseTime(*lastSuccessfulTime); err == nil && !t.After(now) {
			lastSuccess = t
		}
	}
	maxRun := float64(item.MaxRunSeconds)
	c := runCounters{counting: true}
	for _, r := range jobs {
		start, startErr := kube.ParseTime(runStart(r.job, r.done))
		if !r.done {
			c.noteActive(r.job, start, startErr, maxRun, now)
			continue
		}
		superseded := r.failed && !r.at.IsZero() && r.at.Before(lastSuccess)
		if !c.sawFinished {
			c.sawFinished = true
			results["last_run"] = result.OK
			values["lastRun"] = r.job.Metadata.Name
			lastRunResult(r.job, r.failed, superseded, start, startErr, maxRun, results, values)
		}
		if c.counting {
			if r.failed && !superseded {
				c.consecutive++
			} else {
				c.counting = false
			}
		}
	}
	c.finishResults(lastSuccess, results, values)
	values["active"], values["consecutiveFailures"] = c.active, c.consecutive
	if c.stuck > 0 {
		results["active"] = result.Reason(
			"stuck",
			result.Int(int64(c.stuck)),
			result.Labeled("max", result.Dur(maxRun)),
		)
	}
	if c.consecutive > item.MaxConsecutiveFailures {
		results["failures"] = result.Reason(
			"consecutive_failures",
			result.Int(int64(c.consecutive)),
			result.Labeled("max", result.Int(int64(item.MaxConsecutiveFailures))),
		)
	}
}
