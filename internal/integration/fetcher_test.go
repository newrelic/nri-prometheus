// Copyright 2019 New Relic Corporation. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/errors"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/newrelic/nri-prometheus/internal/pkg/endpoints"
	"github.com/newrelic/nri-prometheus/internal/pkg/labels"
	"github.com/newrelic/nri-prometheus/internal/pkg/prometheus"
)

const (
	fetchDuration = 1 * time.Millisecond
	fetchTimeout  = time.Second * 5
	testAccept    = "this-is-a-test"
	workerThreads = 4
	queueLength   = 100
)

type mockClient struct {
	recordedHeader http.Header
}

func (m *mockClient) Do(req *http.Request) (*http.Response, error) {
	m.recordedHeader = req.Header
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(bytes.NewReader([]byte(""))),
	}, nil
}

func TestXHeader(t *testing.T) {
	mClient := mockClient{}
	fetcher := NewFetcher(fetchDuration, fetchTimeout, "this-is-a-test", workerThreads, "", "", true, queueLength)
	fetcher.(*prometheusFetcher).httpClient = &mClient

	pairsCh := fetcher.Fetch([]endpoints.Target{
		{
			URL: url.URL{Scheme: "http", Path: "hello/metrics"},
		},
	})

	select {
	case <-pairsCh:
	case <-time.After(fetchTimeout):
		t.Fatal("can't fetch data")
	}

	accept := mClient.recordedHeader.Get(prometheus.AcceptHeader)
	if accept != testAccept {
		t.Errorf("Expected Accept header %q, got %q", testAccept, accept)
	}

	xPrometheus := mClient.recordedHeader.Get(prometheus.XPrometheusScrapeTimeoutHeader)
	if xPrometheus != "5" {
		t.Errorf("Expected xPrometheus header %q, got %q", "5", xPrometheus)
	}
}

func TestFetcher(t *testing.T) {
	t.Parallel()

	// Given a fetcher
	fetcher := NewFetcher(fetchDuration, fetchTimeout, "", workerThreads, "", "", true, queueLength)
	var invokedURL string
	fetcher.(*prometheusFetcher).getMetrics = func(client prometheus.HTTPDoer, url string, _ string, _ string) (names prometheus.MetricFamiliesByName, e error) {
		invokedURL = url
		return prometheus.MetricFamiliesByName{
			"some-name": dto.MetricFamily{},
		}, nil
	}

	// When it fetches data synchronously
	addr := url.URL{Scheme: "http", Path: "hello/metrics"}
	pairsCh := fetcher.Fetch([]endpoints.Target{
		{
			URL: addr,
		},
	})

	var pair TargetMetrics
	select {
	case pair = <-pairsCh:
	case <-time.After(fetchTimeout):
		t.Fatal("can't fetch data")
	}

	// Then the fetched metric families are submitted
	assert.Equal(t, "http://hello/metrics", pair.Target.URL.String())

	// and the URL is invoked
	assert.Equal(t, "http://hello/metrics", invokedURL)

	invokedURL = ""
}

func TestFetcher_Error(t *testing.T) {
	t.Parallel()

	// Given a fetcher
	fetcher := NewFetcher(time.Millisecond, fetchTimeout, "", workerThreads, "", "", true, queueLength)

	// That fails retrieving data from one of the metrics endpoint
	invokedURLs := make([]string, 0)
	fetcher.(*prometheusFetcher).getMetrics = func(client prometheus.HTTPDoer, url string, _ string, _ string) (names prometheus.MetricFamiliesByName, e error) {
		if strings.Contains(url, "fail") {
			return nil, errors.New("catapun")
		}
		invokedURLs = append(invokedURLs, url)
		return prometheus.MetricFamiliesByName{
			"some-name": dto.MetricFamily{},
		}, nil
	}

	fail := url.URL{Scheme: "http", Path: "fail/metrics"}
	hello := url.URL{Scheme: "http", Path: "hello/metrics"}
	pairsCh := fetcher.Fetch([]endpoints.Target{
		{
			URL: fail,
		},
		{
			URL: hello,
		},
	})

	var pair TargetMetrics
	select {
	case pair = <-pairsCh:
	case <-time.After(fetchTimeout):
		t.Fatal("can't fetch data")
	}

	// No more data is forwarded
	select {
	case p := <-pairsCh: // channel is closed
		assert.Empty(t, p.Target.URL, "no more data should have been submitted", "%#v", p)
	case <-time.After(100 * time.Millisecond):
		require.Fail(t, "fetcher channel should have been closed")
	}

	assert.Equal(t, "http://hello/metrics", pair.Target.URL.String())
	assert.Len(t, invokedURLs, 1)
	assert.Equal(t, "http://hello/metrics", invokedURLs[0])
}

func TestFetcher_ConcurrencyLimit(t *testing.T) {
	t.Parallel()

	// This test fetches a lot of targets and verifies that no more than "workerThreads" are executed in
	// parallel
	parallelTasks := int32(0)
	reportedParallel := make(chan int32, queueLength)

	// Given a Fetcher
	fetcher := NewFetcher(time.Millisecond, fetchTimeout, "", workerThreads, "", "", true, queueLength)

	fetcher.(*prometheusFetcher).getMetrics = func(client prometheus.HTTPDoer, url string, _ string, _ string) (names prometheus.MetricFamiliesByName, e error) {
		defer atomic.AddInt32(&parallelTasks, -1)
		atomic.AddInt32(&parallelTasks, 1)
		reportedParallel <- atomic.LoadInt32(&parallelTasks)
		time.Sleep(10 * time.Millisecond)
		return prometheus.MetricFamiliesByName{"some-name": dto.MetricFamily{}}, nil
	}

	// WHEN it fetches data from a big number of targets
	targets := make([]endpoints.Target, 0, queueLength)
	for i := 0; i < queueLength; i++ {
		addr := url.URL{Scheme: "http", Host: fmt.Sprintf("target%v", i), Path: "/metrics"}
		targets = append(targets, endpoints.Target{URL: addr})
	}
	fetcher.Fetch(targets)

	maxParallel := 0
	timeout := time.After(5 * time.Second)
	for i := 0; i < queueLength; i++ {
		select {
		case val := <-reportedParallel:
			if maxParallel < int(val) {
				maxParallel = int(val)
			}
		case <-timeout:
			require.Fail(t, "timeout while waiting for the targets output")
		}
	}
	// THEN no more than "workerThreads" are executed in parallel
	require.True(t, maxParallel == workerThreads,
		"no more nor less than %v connections should run in parallel. Actually %v", workerThreads, maxParallel)
}

func TestConvertPromMetrics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		target string
		mfs    prometheus.MetricFamiliesByName
		want   []Metric
	}{
		{
			"hotdog-stand",
			prometheus.MetricFamiliesByName{
				"sales": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_COUNTER}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									// use anonymous struct to return *string literal.
									Name:  &(&struct{ x string }{"location"}).x,
									Value: &(&struct{ x string }{"downtown"}).x,
								},
							},
							Counter: &dto.Counter{
								// use anonymous struct to return *float64 literal.
								Value: &(&struct{ x float64 }{137}).x,
							},
						},
					},
				},
				"temperature": dto.MetricFamily{
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_GAUGE}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									Name:  &(&struct{ x string }{"filling"}).x,
									Value: &(&struct{ x string }{"beef"}).x,
								},
							},
							Gauge: &dto.Gauge{
								Value: &(&struct{ x float64 }{165}).x,
							},
						},
					},
				},
				"histogram_example": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_HISTOGRAM}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									// use anonymous struct to return *string literal.
									Name:  &(&struct{ x string }{"histLabelName"}).x,
									Value: &(&struct{ x string }{"histLabelValue"}).x,
								},
							},
							Histogram: &dto.Histogram{
								// use anonymous struct to return *float64 literal.
								SampleCount: &(&struct{ x uint64 }{10}).x,
								SampleSum:   &(&struct{ x float64 }{42}).x,
								Bucket: []*dto.Bucket{
									{
										CumulativeCount: &(&struct{ x uint64 }{42}).x,
										UpperBound:      &(&struct{ x float64 }{100}).x,
									},
									{
										CumulativeCount: &(&struct{ x uint64 }{24}).x,
										UpperBound:      &(&struct{ x float64 }{50}).x,
									},
								},
							},
						},
					},
				},
				"summary_example": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_SUMMARY}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									// use anonymous struct to return *string literal.
									Name:  &(&struct{ x string }{"summaryLabelName"}).x,
									Value: &(&struct{ x string }{"summaryLabelValue"}).x,
								},
							},
							Summary: &dto.Summary{
								// use anonymous struct to return *float64 and *unint64 literal.
								SampleCount: &(&struct{ x uint64 }{10}).x,
								SampleSum:   &(&struct{ x float64 }{42}).x,
								Quantile: []*dto.Quantile{
									{
										Quantile: &(&struct{ x float64 }{0.5}).x,
										Value:    &(&struct{ x float64 }{100}).x,
									},
									{
										Quantile: &(&struct{ x float64 }{0.9}).x,
										Value:    &(&struct{ x float64 }{200}).x,
									},
								},
							},
						},
					},
				},
			},
			[]Metric{
				{
					name:       "sales",
					metricType: metricType_COUNTER,
					value:      float64(137),
					attributes: labels.Set{
						"location":       "downtown",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "count",
						"promMetricType": "counter",
					},
				},
				{
					name:       "temperature",
					metricType: metricType_GAUGE,
					value:      float64(165),
					attributes: labels.Set{
						"filling":        "beef",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "gauge",
						"promMetricType": "gauge",
					},
				},
				{
					name:       "histogram_example",
					metricType: metricType_HISTOGRAM,
					value: &dto.Histogram{
						// use anonymous struct to return *float64 literal.
						SampleCount: &(&struct{ x uint64 }{10}).x,
						SampleSum:   &(&struct{ x float64 }{42}).x,
						Bucket: []*dto.Bucket{
							{
								CumulativeCount: &(&struct{ x uint64 }{42}).x,
								UpperBound:      &(&struct{ x float64 }{100}).x,
							},
							{
								CumulativeCount: &(&struct{ x uint64 }{24}).x,
								UpperBound:      &(&struct{ x float64 }{50}).x,
							},
						},
					},
					attributes: labels.Set{
						"histLabelName":  "histLabelValue",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "histogram",
						"promMetricType": "histogram",
					},
				},
				{
					name:       "summary_example",
					metricType: metricType_SUMMARY,
					value: &dto.Summary{
						// use anonymous struct to return *float64 literal.
						SampleCount: &(&struct{ x uint64 }{10}).x,
						SampleSum:   &(&struct{ x float64 }{42}).x,
						Quantile: []*dto.Quantile{
							{
								Quantile: &(&struct{ x float64 }{0.5}).x,
								Value:    &(&struct{ x float64 }{100}).x,
							},
							{
								Quantile: &(&struct{ x float64 }{0.9}).x,
								Value:    &(&struct{ x float64 }{200}).x,
							},
						},
					},
					attributes: labels.Set{
						"summaryLabelName": "summaryLabelValue",
						"targetName":       "hotdog-stand",
						"nrMetricType":     "summary",
						"promMetricType":   "summary",
					},
				},
			},
		},
		{
			"hotdog-stand",
			prometheus.MetricFamiliesByName{
				"sales": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_COUNTER}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									Name:  &(&struct{ x string }{"location"}).x,
									Value: &(&struct{ x string }{"downtown"}).x,
								},
							},
							Counter: &dto.Counter{
								Value: &(&struct{ x float64 }{140}).x,
							},
						},
					},
				},
				"temperature": dto.MetricFamily{
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_GAUGE}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									Name:  &(&struct{ x string }{"filling"}).x,
									Value: &(&struct{ x string }{"beef"}).x,
								},
							},
							Gauge: &dto.Gauge{
								Value: &(&struct{ x float64 }{135}).x,
							},
						},
					},
				},
				"histogram_example": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_HISTOGRAM}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									// use anonymous struct to return *string literal.
									Name:  &(&struct{ x string }{"histLabelName"}).x,
									Value: &(&struct{ x string }{"histLabelValue"}).x,
								},
							},
							Histogram: &dto.Histogram{
								// use anonymous struct to return *float64 literal.
								SampleCount: &(&struct{ x uint64 }{20}).x,
								SampleSum:   &(&struct{ x float64 }{52}).x,
								Bucket: []*dto.Bucket{
									{
										CumulativeCount: &(&struct{ x uint64 }{52}).x,
										UpperBound:      &(&struct{ x float64 }{200}).x,
									},
									{
										CumulativeCount: &(&struct{ x uint64 }{34}).x,
										UpperBound:      &(&struct{ x float64 }{60}).x,
									},
								},
							},
						},
					},
				},
				"summary_example": dto.MetricFamily{
					// use anonymous struct to return *dto.MetricType literal.
					Type: &(&struct{ x dto.MetricType }{dto.MetricType_SUMMARY}).x,
					Metric: []*dto.Metric{
						{
							Label: []*dto.LabelPair{
								{
									// use anonymous struct to return *string literal.
									Name:  &(&struct{ x string }{"summaryLabelName"}).x,
									Value: &(&struct{ x string }{"summaryLabelValue"}).x,
								},
							},
							Summary: &dto.Summary{
								// use anonymous struct to return *float64 and *unint64 literal.
								SampleCount: &(&struct{ x uint64 }{20}).x,
								SampleSum:   &(&struct{ x float64 }{52}).x,
								Quantile: []*dto.Quantile{
									{
										Quantile: &(&struct{ x float64 }{0.5}).x,
										Value:    &(&struct{ x float64 }{42}).x,
									},
									{
										Quantile: &(&struct{ x float64 }{0.9}).x,
										Value:    &(&struct{ x float64 }{24}).x,
									},
								},
							},
						},
					},
				},
			},
			[]Metric{
				{
					name:       "sales",
					metricType: metricType_COUNTER,
					value:      float64(140),
					attributes: labels.Set{
						"location":       "downtown",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "count",
						"promMetricType": "counter",
					},
				},
				{
					name:       "temperature",
					metricType: metricType_GAUGE,
					value:      float64(135),
					attributes: labels.Set{
						"filling":        "beef",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "gauge",
						"promMetricType": "gauge",
					},
				},
				{
					name:       "histogram_example",
					metricType: metricType_HISTOGRAM,
					value: &dto.Histogram{
						// use anonymous struct to return *float64 literal.
						SampleCount: &(&struct{ x uint64 }{20}).x,
						SampleSum:   &(&struct{ x float64 }{52}).x,
						Bucket: []*dto.Bucket{
							{
								CumulativeCount: &(&struct{ x uint64 }{52}).x,
								UpperBound:      &(&struct{ x float64 }{200}).x,
							},
							{
								CumulativeCount: &(&struct{ x uint64 }{34}).x,
								UpperBound:      &(&struct{ x float64 }{60}).x,
							},
						},
					},
					attributes: labels.Set{
						"histLabelName":  "histLabelValue",
						"targetName":     "hotdog-stand",
						"nrMetricType":   "histogram",
						"promMetricType": "histogram",
					},
				},
				{
					name:       "summary_example",
					metricType: metricType_SUMMARY,
					value: &dto.Summary{
						// use anonymous struct to return *float64 and *unint64 literal.
						SampleCount: &(&struct{ x uint64 }{20}).x,
						SampleSum:   &(&struct{ x float64 }{52}).x,
						Quantile: []*dto.Quantile{
							{
								Quantile: &(&struct{ x float64 }{0.5}).x,
								Value:    &(&struct{ x float64 }{42}).x,
							},
							{
								Quantile: &(&struct{ x float64 }{0.9}).x,
								Value:    &(&struct{ x float64 }{24}).x,
							},
						},
					},
					attributes: labels.Set{
						"summaryLabelName": "summaryLabelValue",
						"targetName":       "hotdog-stand",
						"nrMetricType":     "summary",
						"promMetricType":   "summary",
					},
				},
			},
		},
	}

	for i, test := range tests {
		test := test

		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, test.want, convertPromMetrics(nil, test.target, test.mfs))
		})
	}
}

func TestConvertPromMetricsMultiTargetCollisions(t *testing.T) {
	t.Parallel()

	metric := dto.Metric{
		Label: []*dto.LabelPair{
			{
				// use anonymous struct to return *string literal.
				Name:  &(&struct{ x string }{"name"}).x,
				Value: &(&struct{ x string }{"common-name"}).x,
			},
		},
		Counter: &dto.Counter{
			// use anonymous struct to return *float64 literal.
			Value: &(&struct{ x float64 }{137}).x,
		},
	}

	mfbn := prometheus.MetricFamiliesByName{
		"common-name": dto.MetricFamily{
			// use anonymous struct to return *dto.MetricType literal.
			Type:   &(&struct{ x dto.MetricType }{dto.MetricType_COUNTER}).x,
			Metric: []*dto.Metric{&metric},
		},
	}

	// Process metric scraped from `target-a`.
	convertPromMetrics(nil, "target-a", mfbn)

	// Process similarly named and labeled metric scrapped from `target-b` but with a different value.
	metric.Counter.Value = &(&struct{ x float64 }{100}).x
	convertPromMetrics(nil, "target-b", mfbn)

	// Again process metric scraped from `target-a`.
	// The value of the accumulated count has increased by 1.
	metric.Counter.Value = &(&struct{ x float64 }{138}).x
	nrMetrics := convertPromMetrics(nil, "target-a", mfbn)

	if len(nrMetrics) != 1 {
		t.Errorf("expected a single metric got %d", len(nrMetrics))
		return
	}

	want := Metric{
		name:       "common-name",
		metricType: metricType_COUNTER,
		// Here the delta calculation didn't happen yet.
		value: float64(138),
		attributes: labels.Set{
			"name":           "common-name",
			"targetName":     "target-a",
			"nrMetricType":   "count",
			"promMetricType": "counter",
		},
	}
	assert.Equal(t, nrMetrics[0], want)
}

func TestBearerClient_RedirectPolicy(t *testing.T) {
	t.Parallel()

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600))

	var leakedHits int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			atomic.AddInt32(&leakedHits, 1)
		}
	}))
	defer attacker.Close()

	var gotAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross-host":
			http.Redirect(w, r, attacker.URL+"/stolen?sig=query-secret", http.StatusFound)
		case "/same-host":
			http.Redirect(w, r, "/metrics", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop?sig=loop-secret", http.StatusFound)
		case "/bad-location":
			http.Redirect(w, r, "/a%zz?sig=location-secret", http.StatusFound)
		case "/metrics":
			gotAuth = r.Header.Get("Authorization")
		}
	}))
	defer target.Close()

	fetcher := NewFetcher(fetchDuration, fetchTimeout, "", workerThreads, tokenFile, "", true, queueLength)
	client := fetcher.(*prometheusFetcher).bearerClient

	get := func(rawURL string) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		require.NoError(t, err)
		return client.Do(req)
	}

	t.Run("cross-host redirect is not followed", func(t *testing.T) {
		_, err := get(target.URL + "/cross-host")
		require.ErrorIs(t, err, errRedirectRefused)
		assert.Zero(t, atomic.LoadInt32(&leakedHits), "bearer token was sent to the redirect host")
		assert.NotContains(t, err.Error(), "query-secret", "redirect location should be redacted")
	})

	t.Run("redirect limit error is redacted", func(t *testing.T) {
		_, err := get(target.URL + "/loop")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "loop-secret", "redirect location should be redacted")
	})

	t.Run("unparsable redirect location is redacted", func(t *testing.T) {
		_, err := get(target.URL + "/bad-location")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "location-secret", "redirect location should be redacted")
	})

	t.Run("errors for the requested URL are not redacted", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		_, err := get(closed.URL + "/metrics")
		require.Error(t, err)
		assert.Contains(t, err.Error(), closed.URL+"/metrics")
	})

	t.Run("same-host redirect keeps the token", func(t *testing.T) {
		resp, err := get(target.URL + "/same-host")
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, "Bearer secret-token", gotAuth)
	})
}

func TestSameEndpoint(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		orig, dest string
		want       bool
	}{
		{"https://svc.ns/metrics", "https://svc.ns/other", true},
		{"http://svc", "http://svc:80", true},
		{"https://svc:443", "https://svc", true},
		{"https://Svc.NS", "https://svc.ns", true},
		{"http://svc", "https://svc", true},
		{"http://svc:8080", "https://svc:8080", true},
		{"http://[fd00::1]", "https://[fd00::1]", true},
		{"https://svc", "http://svc", false},
		{"https://svc.ns", "https://svc.ns.", false},
		{"http://svc:8080", "https://svc", false},
		{"http://10.0.0.5:9100", "https://10.0.0.5", false},
		{"https://[fd00::1]", "https://[fd00::2]", false},
		{"http://svc:8080", "https://svc:9443", false},
		{"https://svc:8443", "https://svc:9443", false},
		{"https://svc.ns", "https://svc.ns.svc.cluster.local", false},
		{"https://example.com", "https://www.example.com", false},
		{"https://kubernetes.default.svc", "http://192.168.26.142:19091", false},
	} {
		orig, err := url.Parse(tc.orig)
		require.NoError(t, err)
		dest, err := url.Parse(tc.dest)
		require.NoError(t, err)
		assert.Equal(t, tc.want, sameEndpoint(orig, dest), "%s -> %s", tc.orig, tc.dest)
	}
}
