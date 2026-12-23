// Package journey runs isolated, authenticated content checks for the Argus scheduler.
package journey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"io"
	"log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/storage/memory"

	git "github.com/go-git/go-git/v5"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const (
	sensor     = "sensor.ups_input_voltage"
	marker     = "Kingfisheramberquartz"
	repository = "https://git.noqer.com/argus-journey/sample.git"
	maxBody    = 1 << 20
)

var id = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type runner struct {
	client *http.Client
	secret func(string) string
}

func credential(name string) string {
	b, err := os.ReadFile("/etc/journeys/" + name)
	if err != nil {
		return ""
	}
	return string(b)
}

func secureClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 32768,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{
					tls.X25519MLKEM768,
					tls.SecP256r1MLKEM768,
					tls.SecP384r1MLKEM1024,
				},
			},
		},
	}
}

// Serve exposes only fixed operations. The pod has no Kubernetes API token.
// Each request performs a fresh attempt. No upstream text crosses this boundary.
func Serve() error {
	c := secureClient()
	client.InstallProtocol("https", githttp.NewClient(c))
	r := runner{c, credential}
	mux := http.NewServeMux()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	mux.HandleFunc(
		"GET /ready",
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	)
	for name, check := range map[string]func(context.Context) bool{
		"immich":         r.photo,
		"paperless-ngx":  r.search,
		"forgejo":        r.clone,
		"home-assistant": r.sensor,
		"vaultwarden":    r.vault,
	} {
		mux.HandleFunc("GET /"+name, attempt(func(ctx context.Context) bool {
			started := time.Now().UTC()
			ok := check(ctx) && ctx.Err() == nil
			logger.InfoContext(
				ctx,
				"Journey completed",
				slog.String("journey", name),
				slog.Time("started", started),
				slog.Bool("passed", ok),
			)
			return ok
		}))
	}
	server := http.Server{
		Addr:           ":8082",
		Handler:        mux,
		ReadTimeout:    5 * time.Second,
		WriteTimeout:   40 * time.Second,
		IdleTimeout:    5 * time.Second,
		MaxHeaderBytes: 4096,
		ErrorLog:       log.New(io.Discard, "", 0),
	}
	return server.ListenAndServe()
}

func attempt(check func(context.Context) bool) http.HandlerFunc {
	busy := make(chan struct{}, 1)
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), 35*time.Second)
		defer cancel()
		if !check(ctx) || ctx.Err() != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func fetch(c *http.Client, req *http.Request) []byte {
	req.Header.Set("Cache-Control", "no-cache")
	res, err := c.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(data) > maxBody {
		return nil
	}
	return data
}

func (r runner) get(ctx context.Context, url, header, prefix, key string) []byte {
	if key == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil
	}
	req.Header.Set(header, prefix+key)
	return fetch(r.client, req)
}

func (r runner) photo(ctx context.Context) bool {
	asset := r.secret("asset")
	if !id.MatchString(asset) {
		return false
	}
	data := r.get(
		ctx,
		"https://immich.noqer.com/api/assets/"+asset+"/original",
		"x-api-key",
		"",
		r.secret("immich"),
	)
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != r.secret("sha256") {
		return false
	}
	img, err := png.Decode(bytes.NewReader(data))
	return err == nil && img.Bounds().Dx() == 96 && img.Bounds().Dy() == 64
}

func (r runner) search(ctx context.Context) bool {
	var result struct {
		Count   int `json:"count"`
		Results []struct {
			ID      int    `json:"id"`
			Title   string `json:"title"`
			Content string `json:"content"`
		} `json:"results"`
	}
	data := r.get(
		ctx,
		"https://paperless.noqer.com/api/documents/?query="+marker,
		"Authorization",
		"Token ",
		r.secret("paperless"),
	)
	if json.Unmarshal(data, &result) != nil || result.Count != 1 || len(result.Results) != 1 {
		return false
	}
	d := result.Results[0]
	return d.ID > 0 && d.Title == "Argus search control" &&
		strings.TrimSpace(d.Content) == "Argus search control. "+marker+" marks the sample page."
}

func (r runner) sensor(ctx context.Context) bool {
	cert, err := tls.LoadX509KeyPair("/etc/identity/tls.crt", "/etc/identity/tls.key")
	if err != nil {
		return false
	}
	c := secureClient()
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		return false
	}
	tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
	r.client = c
	data := r.get(
		ctx,
		"https://homeassistant.noqer.com/api/states/"+sensor,
		"Authorization",
		"Bearer ",
		r.secret("ha"),
	)
	return current(data, time.Now())
}

func current(data []byte, now time.Time) bool {
	var s struct {
		ID         string    `json:"entity_id"`
		State      string    `json:"state"`
		Reported   time.Time `json:"last_reported"`
		Updated    time.Time `json:"last_updated"`
		Attributes struct {
			Unit  string `json:"unit_of_measurement"`
			Class string `json:"device_class"`
		} `json:"attributes"`
	}
	if json.Unmarshal(data, &s) != nil || s.ID != sensor || s.Attributes.Unit != "V" ||
		s.Attributes.Class != "voltage" {
		return false
	}
	t := s.Reported
	if t.IsZero() {
		t = s.Updated
	}
	volts, err := strconv.ParseFloat(s.State, 64)
	return err == nil && !math.IsNaN(volts) && volts >= 0 && volts < 300 && !t.After(now) &&
		now.Sub(t) <= 10*time.Minute
}

func (r runner) clone(ctx context.Context) bool {
	token := r.secret("forgejo")
	if token == "" {
		return false
	}
	repo, err := git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{
		URL:           repository,
		Auth:          &githttp.BasicAuth{Username: "argus-journey", Password: token},
		ReferenceName: plumbing.NewBranchReferenceName("main"),
		SingleBranch:  true,
		Tags:          git.NoTags,
	})
	if err != nil {
		return false
	}
	head, err := repo.Head()
	if err != nil {
		return false
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return false
	}
	file, err := commit.File("check.txt")
	if err != nil || file.Size > 128 {
		return false
	}
	value, err := file.Contents()
	return err == nil && value == "Argus clone control 0327\n"
}
