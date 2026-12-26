package ftp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const storageURL = "https://store.example"

// partsServer is a workspace and its storage that take uploads in parts. Each slot is named after
// its place in the request: up-0, up-1.
type partsServer struct {
	threshold int64 // 0 makes no offer
	nullURL   bool  // upload_url is null, as for a file over the single PUT limit
	partSize  int64
	// intercept answers a request in place of the server when it returns a response or an error.
	// name is "create", "start", "sign", "put", "trigger", "abort" or "status"; nth counts from 1 per name.
	intercept func(name string, nth int, r *http.Request) (*http.Response, error)

	mu       sync.Mutex
	counts   map[string]int
	log      []string // name and slot, with the part number where there is one
	create   map[string]any
	stored   map[string]map[int][]byte // slot -> part number -> bytes; part 0 is the single PUT
	sizes    map[string]int64
	urls     map[string]int // how often each signed link was used
	signed   int
	inFlight int
	maxPuts  int
}

func (s *partsServer) client() *client.AlpaconClient {
	s.counts, s.stored, s.sizes, s.urls = map[string]int{}, map[string]map[int][]byte{}, map[string]int64{}, map[string]int{}
	return &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: &http.Client{Transport: s}}
}

func (s *partsServer) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[name]
}

func (s *partsServer) content(slot string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []byte
	for _, number := range slices.Sorted(maps.Keys(s.stored[slot])) {
		all = append(all, s.stored[slot][number]...)
	}
	return all
}

func (s *partsServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	name, slot := s.route(r)
	s.mu.Lock()
	s.counts[name]++
	nth := s.counts[name]
	entry := name + " " + slot
	if part := r.URL.Query().Get("part"); part != "" {
		entry += "/" + part
	}
	s.log = append(s.log, entry)
	s.mu.Unlock()
	if name == "put" {
		s.mu.Lock()
		s.urls[r.URL.String()]++ // before intercept, so a link whose PUT failed counts as used
		s.inFlight++
		s.maxPuts = max(s.maxPuts, s.inFlight)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inFlight--
			s.mu.Unlock()
		}()
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if s.intercept != nil {
		if resp, err := s.intercept(name, nth, r); resp != nil || err != nil {
			return s.sent(resp, r), err
		}
	}
	return s.sent(s.serve(name, slot, r), r), nil
}

func (s *partsServer) sent(resp *http.Response, r *http.Request) *http.Response {
	if resp != nil {
		resp.Request = r
	}
	return resp
}

func (s *partsServer) route(r *http.Request) (name, slot string) {
	if r.URL.Host == strings.TrimPrefix(storageURL, "https://") {
		return "put", strings.Trim(r.URL.Path, "/")
	}
	if strings.HasPrefix(r.URL.Path, "/api/servers/") {
		return "server", ""
	}
	path := strings.TrimPrefix(r.URL.Path, uploadAPIURL)
	switch path {
	case "", "bulk/":
		return "create", ""
	case "bulk-upload/":
		return "trigger", "all"
	}
	slot, action, _ := strings.Cut(path, "/")
	switch action {
	case "multipart/":
		if r.Method == http.MethodDelete {
			return "abort", slot
		}
		return "start", slot
	case "parts/":
		return "sign", slot
	case "upload/":
		return "trigger", slot
	}
	return "status", slot
}

func (s *partsServer) serve(name, slot string, r *http.Request) *http.Response {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return answer(500, `{}`)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "server":
		return answer(200, `{"count":1,"results":[{"id":"server-id","name":"my-server"}]}`)
	case "create":
		_ = json.Unmarshal(body, &s.create)
		names, bulk := s.create["names"].([]any)
		if !bulk {
			names = []any{s.create["name"]}
		}
		items := []map[string]any{}
		for i, file := range names {
			id := "up-" + strconv.Itoa(i)
			item := map[string]any{"id": id, "name": file, "upload_url": storageURL + "/" + id}
			if s.nullURL {
				item["upload_url"] = nil
			}
			if s.threshold > 0 {
				item["multipart"] = map[string]any{"threshold": s.threshold}
			}
			s.stored[id] = map[int][]byte{}
			items = append(items, item)
		}
		out, _ := json.Marshal(items)
		if !bulk {
			out, _ = json.Marshal(items[0])
		}
		return answer(201, string(out))
	case "start":
		var req struct{ Size int64 }
		_ = json.Unmarshal(body, &req)
		s.sizes[slot] = req.Size
		return answer(200, fmt.Sprintf(`{"part_size":%d,"part_count":%d}`, s.partSize, (req.Size-1)/s.partSize+1))
	case "sign":
		var req struct{ Parts []uploadPart }
		_ = json.Unmarshal(body, &req)
		if len(req.Parts) == 0 || len(req.Parts) > 16 {
			return answer(400, `{"detail":"1 to 16 parts"}`)
		}
		grants := []partGrant{}
		for _, part := range slices.Backward(req.Parts) { // the client must match parts by number, not by place
			s.signed++
			grants = append(grants, partGrant{part.Number, fmt.Sprintf("%s/%s?part=%d&sig=%d", storageURL, slot, part.Number, s.signed),
				map[string]string{"x-amz-checksum-sha256": part.SHA256}})
		}
		out, _ := json.Marshal(map[string]any{"parts": grants, "link_expires_at": "2027-01-01T00:00:00Z"})
		return answer(200, string(out))
	case "put":
		number, _ := strconv.Atoi(r.URL.Query().Get("part"))
		if number > 0 {
			digest := sha256.Sum256(body)
			if s.urls[r.URL.String()] > 1 || r.Header.Get("x-amz-checksum-sha256") != hex.EncodeToString(digest[:]) || r.ContentLength != int64(len(body)) {
				return answer(400, "")
			}
		}
		s.stored[slot][number] = body
		return answer(200, "")
	case "trigger":
		return answer(200, `{}`)
	case "abort":
		return answer(204, "")
	}
	return answer(200, `{"success":true}`)
}

func writeSource(t *testing.T, name string, size int) (path string, content []byte) {
	t.Helper()
	content = make([]byte, size)
	for i := range content {
		content[i] = byte(i*7 + i/251)
	}
	path = filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, content, 0600))
	return path, content
}

func uploadPaths(t *testing.T, ac *client.AlpaconClient, paths ...string) ([]TransferResult, error) {
	t.Helper()
	files, err := PrepareUploadFiles(paths)
	require.NoError(t, err)
	defer files.Close()
	return files.Upload(ac, "my-server:/remote/", "", "", false, "")
}

func TestUploadSendsAFileInPartsFromTheOfferedThreshold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		size      int
		threshold int64
		nullURL   bool
		starts    int
		puts      int
	}{
		{"no offer", 100, 0, false, 0, 1},
		{"one byte below", 99, 100, false, 0, 1},
		{"at the threshold", 100, 100, false, 1, 10},
		{"one byte above", 101, 100, false, 1, 11},
		{"more parts than one request signs", 400, 100, false, 1, 40},
		{"empty file", 0, 100, false, 0, 1},
		{"no single PUT URL below the threshold", 100, 1000, true, 1, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &partsServer{threshold: tc.threshold, nullURL: tc.nullURL, partSize: 10}
			path, content := writeSource(t, "data.bin", tc.size)

			results, err := uploadPaths(t, s.client(), path)

			require.NoError(t, err)
			assert.Equal(t, TransferCompleted, results[0].Status)
			assert.Equal(t, true, s.create["multipart"])
			assert.InDelta(t, tc.size, s.create["declared_size"], 0)
			assert.Equal(t, tc.starts, s.count("start"))
			assert.Equal(t, tc.puts, s.count("put"))
			assert.Equal(t, 1, s.count("trigger"))
			assert.Zero(t, s.count("abort"))
			assert.True(t, bytes.Equal(content, s.content("up-0")), "storage holds other bytes than the file")
		})
	}
}

func TestWantsParts(t *testing.T) {
	t.Parallel()
	offer := &partsOffer{Threshold: 100}
	for _, tc := range []struct {
		name     string
		response UploadResponse
		size     int64
		want     bool
	}{
		{"no offer", UploadResponse{UploadURL: storageURL}, uploadSizeLimit + 1, false},
		{"below the threshold", UploadResponse{UploadURL: storageURL, Multipart: offer}, 99, false},
		{"at the threshold", UploadResponse{UploadURL: storageURL, Multipart: offer}, 100, true},
		{"no single PUT URL", UploadResponse{Multipart: offer}, 99, true},
		{"empty file", UploadResponse{Multipart: offer}, 0, false},
		{"at the single PUT limit", UploadResponse{UploadURL: storageURL, Multipart: &partsOffer{Threshold: 1 << 40}}, uploadSizeLimit, false},
		{"over the single PUT limit", UploadResponse{UploadURL: storageURL, Multipart: &partsOffer{Threshold: 1 << 40}}, uploadSizeLimit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.response.wantsParts(tc.size))
		})
	}
}

func TestUploadsOfABatchShareFourPartSlots(t *testing.T) {
	t.Parallel()
	a, _ := writeSource(t, "a.bin", 400)
	b, _ := writeSource(t, "b.bin", 400)
	synctest.Test(t, func(t *testing.T) {
		s := &partsServer{threshold: 100, partSize: 10}
		s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
			if name == "put" {
				time.Sleep(time.Second)
			}
			return nil, nil
		}
		start := time.Now()

		_, err := uploadPaths(t, s.client(), a, b)

		require.NoError(t, err)
		assert.Equal(t, 4, s.maxPuts)
		assert.Less(t, time.Since(start), 24*time.Second) // 80 parts over 4 slots, and the wait for the result
	})
}

func TestUploadSendsOnlyTheLargeFilesOfABatchInParts(t *testing.T) {
	t.Parallel()
	s := &partsServer{threshold: 100, partSize: 10}
	small, smallContent := writeSource(t, "small.bin", 20)
	large, largeContent := writeSource(t, "large.bin", 305)
	other, otherContent := writeSource(t, "other.bin", 200)

	results, err := uploadPaths(t, s.client(), small, large, other)

	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, true, s.create["multipart"])
	assert.Equal(t, 2, s.count("start"))
	assert.Equal(t, 1, s.count("trigger"))
	assert.True(t, bytes.Equal(smallContent, s.content("up-0")), "small.bin differs")
	assert.True(t, bytes.Equal(largeContent, s.content("up-1")), "large.bin differs")
	assert.True(t, bytes.Equal(otherContent, s.content("up-2")), "other.bin differs")
}

func TestUploadFolderSendsALargeZipInParts(t *testing.T) {
	t.Parallel()
	s := &partsServer{threshold: 50, partSize: 64}
	folder := filepath.Join(t.TempDir(), "site")
	require.NoError(t, os.MkdirAll(folder, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "a.txt"), []byte("abc"), 0600))

	_, err := UploadFolder(s.client(), []string{folder}, "my-server:/remote/", "", "", false, "")

	require.NoError(t, err)
	assert.Equal(t, true, s.create["multipart"])
	assert.InDelta(t, len(s.content("up-0")), s.create["declared_size"], 0)
	archive, err := zip.NewReader(bytes.NewReader(s.content("up-0")), int64(len(s.content("up-0"))))
	require.NoError(t, err)
	require.Len(t, archive.File, 1)
	assert.Equal(t, "site/a.txt", archive.File[0].Name)
	assert.Equal(t, 1, s.count("start"))
}

func TestUploadPartDigestsMatchTheContractSample(t *testing.T) {
	t.Parallel()
	var digests []string
	s := &partsServer{threshold: 1, partSize: 16 << 20}
	s.intercept = func(name string, _ int, r *http.Request) (*http.Response, error) {
		if name == "sign" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req struct{ Parts []uploadPart }
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("unreadable parts request: %v", err)
			}
			for _, part := range req.Parts {
				digests = append(digests, fmt.Sprintf("%d %d %s", part.Number, part.Size, part.SHA256))
			}
		}
		return nil, nil
	}
	path := filepath.Join(t.TempDir(), "sample.bin")
	require.NoError(t, os.WriteFile(path, append(make([]byte, 16<<20), "abc"...), 0600))

	_, err := uploadPaths(t, s.client(), path)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"1 16777216 080acf35a507ac9849cfcba47dc2ad83e01b75663a516279c8b9d243b719643e",
		"2 3 ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	}, digests)
}

// failPart fails the first times PUTs of part number and lets every other request through.
func failPart(number string, times int, fail func(r *http.Request) (*http.Response, error)) func(string, int, *http.Request) (*http.Response, error) {
	var mu sync.Mutex
	return func(name string, _ int, r *http.Request) (*http.Response, error) {
		if name != "put" || r.URL.Query().Get("part") != number {
			return nil, nil
		}
		mu.Lock()
		failing := times > 0
		times--
		mu.Unlock()
		if !failing {
			return nil, nil
		}
		return fail(r)
	}
}

func refuse(status int, headers ...string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) { return answer(status, "", headers...), nil }
}

func breakOff(r *http.Request) (*http.Response, error) {
	_, _ = io.ReadFull(r.Body, make([]byte, 3))
	return nil, errors.New("connection reset by peer")
}

func neverConnect(*http.Request) (*http.Response, error) {
	return nil, errors.New("network is unreachable")
}

func stall(r *http.Request) (*http.Response, error) {
	_, _ = io.ReadFull(r.Body, make([]byte, 3))
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestUploadRetriesOnlyTheFailedPartWithANewLink(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		times int
		fail  func(*http.Request) (*http.Response, error)
		atLst time.Duration
	}{
		{"expired link 403", 1, refuse(403), 0},
		{"expired link 400", 1, refuse(400), 0},
		{"storage error until the last retry", maxPartRetries, refuse(500), 0},
		{"throttled", 1, refuse(429, "Retry-After", "45"), 45 * time.Second},
		{"connection broken more often than storage may refuse", maxPartRetries + 3, breakOff, 0},
		{"no connection for minutes", 11, neverConnect, 3 * time.Minute},
		{"stalled", 1, stall, partIdleTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, content := writeSource(t, "data.bin", 100)
			synctest.Test(t, func(t *testing.T) {
				s := &partsServer{threshold: 100, partSize: 10, intercept: failPart("3", tc.times, tc.fail)}
				start := time.Now()

				_, err := uploadPaths(t, s.client(), path)

				require.NoError(t, err)
				assert.True(t, bytes.Equal(content, s.content("up-0")), "storage holds other bytes than the file")
				assert.Equal(t, 10+tc.times, s.count("put"))
				assert.Equal(t, 1+tc.times, s.count("sign"))
				assert.Equal(t, 1, s.count("start"))
				assert.Zero(t, s.count("abort"))
				assert.GreaterOrEqual(t, time.Since(start), tc.atLst)
			})
		})
	}
}

func TestUploadThatCannotStoreAPartIsCanceled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fail    func(*http.Request) (*http.Response, error)
		message string
		puts    int // of the failing part, 0 when time bounds them
	}{
		{"storage keeps refusing", refuse(500), "part 3 of 10 failed after 6 attempts: upload failed with status 500", 6},
		{"storage stays unreachable while the workspace answers", neverConnect, "storage could not be reached for 5m0s", 0},
		{"every connection breaks", breakOff, "storage could not be reached for 5m0s", 0},
		{"every connection stalls", stall, "storage could not be reached for 5m0s", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, _ := writeSource(t, "data.bin", 100)
			synctest.Test(t, func(t *testing.T) {
				s := &partsServer{threshold: 100, partSize: 10, intercept: failPart("3", 1<<30, tc.fail)}
				start := time.Now()

				results, err := uploadPaths(t, s.client(), path)

				require.ErrorContains(t, err, tc.message)
				assert.Equal(t, TransferFailed, results[0].Status)
				assert.Equal(t, 1, s.count("abort"))
				assert.Zero(t, s.count("trigger"))
				assert.Less(t, time.Since(start), 20*time.Minute)
				if tc.puts > 0 {
					assert.Len(t, slices.DeleteFunc(slices.Clone(s.log), func(e string) bool { return e != "put up-0/3" }), tc.puts)
				}
			})
		})
	}
}

func TestUploadRepeatsRequestsTheServerAnswersTheSameWay(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"start", "sign", "abort"} {
		for _, tc := range []struct {
			name string
			fail func() (*http.Response, error)
		}{
			{"lost", func() (*http.Response, error) { return nil, errors.New("connection reset by peer") }},
			{"storage unavailable", func() (*http.Response, error) {
				return answer(503, `{"code":"webftp_storage_unavailable"}`), nil
			}},
		} {
			t.Run(step+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				path, _ := writeSource(t, "data.bin", 100)
				synctest.Test(t, func(t *testing.T) {
					s := &partsServer{threshold: 100, partSize: 10}
					s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
						if name == step && nth <= 2 {
							return tc.fail()
						}
						if step == "abort" && name == "trigger" {
							return answer(409, `{"code":"webftp_transfer_conflict"}`), nil
						}
						return nil, nil
					}

					_, err := uploadPaths(t, s.client(), path)

					assert.Equal(t, 3, s.count(step))
					if step == "abort" {
						assert.Equal(t, "webftp_transfer_conflict", utils.StructuredErrorCode(err))
						return
					}
					require.NoError(t, err)
				})
			})
		}
	}
}

func TestUploadResendsOnlyThePartsTheServerMisses(t *testing.T) {
	t.Parallel()
	t.Run("single", func(t *testing.T) {
		t.Parallel()
		s := &partsServer{threshold: 100, partSize: 10}
		s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
			if name == "trigger" && nth == 1 {
				return answer(409, `{"code":"webftp_multipart_incomplete","parts":[2,7]}`), nil
			}
			return nil, nil
		}
		path, content := writeSource(t, "data.bin", 100)
		_, err := uploadPaths(t, s.client(), path)
		require.NoError(t, err)
		assert.Equal(t, 12, s.count("put"))
		assert.Equal(t, 2, s.count("trigger"))
		resent := slices.Clone(s.log[slices.Index(s.log, "trigger up-0")+1:])
		slices.Sort(resent)
		assert.Equal(t, []string{"put up-0/2", "put up-0/7", "sign up-0", "status up-0", "trigger up-0"}, resent)
		assert.True(t, bytes.Equal(content, s.content("up-0")), "storage holds other bytes than the file")
	})
	t.Run("batch", func(t *testing.T) {
		t.Parallel()
		s := &partsServer{threshold: 100, partSize: 10}
		s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
			if name == "trigger" && nth == 1 {
				return answer(409, `{"code":"webftp_multipart_incomplete","items":[{"id":"up-1","parts":[4]}]}`), nil
			}
			return nil, nil
		}
		a, _ := writeSource(t, "a.bin", 100)
		b, _ := writeSource(t, "b.bin", 100)
		_, err := uploadPaths(t, s.client(), a, b)
		require.NoError(t, err)
		assert.Equal(t, 21, s.count("put"))
		assert.Contains(t, s.log[slices.Index(s.log, "trigger all"):], "put up-1/4")
	})
	for _, body := range []string{`"parts":[2]`, `"parts":[11]`, `"parts":[]`, `"items":[{"id":"other","parts":[1]}]`} {
		t.Run("gives up on "+strings.NewReplacer("[", " ", "]", " ", "{", " ", "}", " ").Replace(body), func(t *testing.T) {
			t.Parallel()
			s := &partsServer{threshold: 100, partSize: 10}
			s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
				if name == "trigger" {
					return answer(409, `{"code":"webftp_multipart_incomplete",`+body+`}`), nil
				}
				return nil, nil
			}
			path, _ := writeSource(t, "data.bin", 100)
			_, err := uploadPaths(t, s.client(), path)
			require.ErrorContains(t, err, "still missing parts")
			assert.Equal(t, utils.WebFTPMultipartIncomplete, utils.StructuredErrorCode(err))
			assert.LessOrEqual(t, s.count("trigger"), maxResendRounds+1)
			assert.Equal(t, 1, s.count("abort"))
		})
	}
}

func TestUploadTriggerInPartsIsRepeatedOnlyWhenTheServerDidNotAct(t *testing.T) {
	t.Parallel()
	path, _ := writeSource(t, "data.bin", 100)
	for _, tc := range []struct {
		name string
		fail func() (*http.Response, error)
	}{
		{"storage unavailable", func() (*http.Response, error) { return answer(503, `{"code":"webftp_storage_unavailable"}`), nil }},
		{"throttled", func() (*http.Response, error) { return answer(429, `{}`, "Retry-After", "2"), nil }},
		{"never sent", func() (*http.Response, error) { return neverConnect(nil) }},
	} {
		for _, times := range []int{3, 1 << 30} {
			t.Run(fmt.Sprintf("%s %d times", tc.name, times), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					s := &partsServer{threshold: 100, partSize: 10}
					s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
						if name == "trigger" && nth <= times {
							return tc.fail()
						}
						return nil, nil
					}
					start := time.Now()
					results, err := uploadPaths(t, s.client(), path)
					if times == 3 {
						require.NoError(t, err)
						assert.Equal(t, 4, s.count("trigger"))
						return
					}
					require.Error(t, err)
					assert.Equal(t, TransferFailed, results[0].Status)
					assert.Equal(t, 1, s.count("abort"))
					assert.InDelta(t, connectionLossLimit.Seconds(), time.Since(start).Seconds(), 31)
				})
			})
		}
	}
	t.Run("refused by the server but the cancellation says it was taken", func(t *testing.T) {
		t.Parallel()
		for _, abort := range []int{204, 409} {
			s := &partsServer{threshold: 100, partSize: 10}
			s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
				switch name {
				case "trigger":
					return answer(500, `{}`), nil
				case "abort":
					return answer(abort, `{}`), nil
				}
				return nil, nil
			}
			results, err := uploadPaths(t, s.client(), path)
			require.Error(t, err)
			assert.Equal(t, 1, s.count("trigger"))
			assert.Equal(t, map[int]string{204: TransferFailed, 409: TransferPending}[abort], results[0].Status)
		}
	})
	t.Run("gateway error", func(t *testing.T) {
		t.Parallel()
		s := &partsServer{threshold: 100, partSize: 10}
		s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
			if name == "trigger" {
				return answer(502, `bad gateway`), nil
			}
			return nil, nil
		}
		results, err := uploadPaths(t, s.client(), path)
		require.Error(t, err)
		assert.Equal(t, TransferPending, results[0].Status)
		assert.Equal(t, 1, s.count("trigger"))
		assert.Zero(t, s.count("abort"))
	})
}

// Serial: it swaps the process streams, since an agent is never prompted for MFA.
func TestUploadTriggerInPartsAfterMFAFollowsTheSameRules(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	path, _ := writeSource(t, "data.bin", 100)
	for _, tc := range []struct {
		name     string
		second   *http.Response
		triggers int
		status   string
	}{
		{"accepted", nil, 2, TransferCompleted},
		{"bare 503", answer(503, "unavailable"), 2, TransferFailed},
		{"502", answer(502, "bad gateway"), 2, TransferPending},
		{"storage unavailable", answer(503, `{"code":"webftp_storage_unavailable"}`), 3, TransferCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.CaptureOutput(t, func() {
				synctest.Test(t, func(t *testing.T) {
					s := &partsServer{threshold: 100, partSize: 10}
					s.intercept = func(name string, nth int, r *http.Request) (*http.Response, error) {
						switch {
						case strings.HasPrefix(r.URL.Path, "/api/auth0/"):
							return answer(200, `{"mfa_url":"https://example.com/mfa","completed":true}`), nil
						case name == "trigger" && nth == 1:
							return answer(403, mfaRefusal), nil
						case name == "trigger" && nth == 2:
							return tc.second, nil
						}
						return nil, nil
					}
					ac := s.client()
					ac.WorkspaceName = "my-workspace"
					results, _ := uploadPaths(t, ac, path)
					assert.Equal(t, tc.triggers, s.count("trigger"))
					assert.Equal(t, tc.status, results[0].Status)
				})
			})
		})
	}
}

func TestUploadRefusedPartwayKeepsTheRefusalAndCancelsEveryFile(t *testing.T) {
	t.Parallel()
	s := &partsServer{threshold: 100, partSize: 10}
	s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
		if name == "sign" && nth >= 3 {
			return answer(403, `{"code":"work_session_expired","detail":"The work session has ended."}`), nil
		}
		return nil, nil
	}
	a, _ := writeSource(t, "a.bin", 400)
	b, _ := writeSource(t, "b.bin", 400)

	results, err := uploadPaths(t, s.client(), a, b)

	assert.Equal(t, "work_session_expired", utils.StructuredErrorCode(err))
	for _, result := range results {
		assert.Equal(t, TransferFailed, result.Status)
	}
	assert.Equal(t, s.count("start"), s.count("abort"))
	assert.Zero(t, s.count("trigger"))
}

func TestUploadStopsWhenTheFileChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		size int
		at   string
		nth  int
	}{
		{"between batches", 400, "sign", 2},
		{"during the last part", 100, "put", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, _ := writeSource(t, "data.bin", tc.size)
			f, err := os.Open(path)
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			s := &partsServer{threshold: 100, partSize: 10}
			s.intercept = func(name string, nth int, _ *http.Request) (*http.Response, error) {
				if name == tc.at && nth == tc.nth {
					later := time.Now().Add(time.Hour)
					assert.NoError(t, os.Chtimes(path, later, later))
				}
				return nil, nil
			}

			_, err = executeSingleUpload(s.client(), &UploadRequest{Name: "data.bin", Server: "server-id", Multipart: true}, f)

			require.ErrorIs(t, err, errSourceChanged)
			assert.Equal(t, 1, s.count("abort"))
			assert.Zero(t, s.count("trigger"))
		})
	}
}

func TestUploadWhosePutLinkExpiredGoesInParts(t *testing.T) {
	t.Parallel()
	for _, status := range []int{400, 403, 500} {
		for _, threshold := range []int64{0, 1000} {
			t.Run(fmt.Sprintf("status %d threshold %d", status, threshold), func(t *testing.T) {
				t.Parallel()
				s := &partsServer{threshold: threshold, partSize: 10}
				s.intercept = func(name string, _ int, r *http.Request) (*http.Response, error) {
					if name == "put" && r.URL.RawQuery == "" {
						return answer(status, ""), nil
					}
					return nil, nil
				}
				path, content := writeSource(t, "data.bin", 100)
				_, err := uploadPaths(t, s.client(), path)
				if status == 500 || threshold == 0 {
					require.EqualError(t, err, fmt.Sprintf("upload failed with status %d", status))
					assert.Zero(t, s.count("start"))
					return
				}
				require.NoError(t, err)
				assert.True(t, bytes.Equal(content, s.content("up-0")), "storage holds other bytes than the file")
			})
		}
	}
}

func TestUploadRefusesAnUnusablePlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, plan string }{
		{"no fields", `{}`},
		{"count too low", `{"part_size":10,"part_count":9}`},
		{"negative size", `{"part_size":-10,"part_count":10}`},
		{"zeros", `{"part_size":0,"part_count":0}`},
		{"a list", `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &partsServer{threshold: 100, partSize: 10}
			s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
				if name == "start" {
					return answer(200, tc.plan), nil
				}
				return nil, nil
			}
			path, _ := writeSource(t, "data.bin", 100)
			_, err := uploadPaths(t, s.client(), path)
			require.ErrorContains(t, err, "invalid part size")
			assert.Zero(t, s.count("put"))
			assert.Equal(t, 1, s.count("abort"))
		})
	}
}

func TestUploadOverTheSinglePutLimitWithoutAnOfferSendsNothing(t *testing.T) {
	t.Parallel()
	small := &UploadResponse{ID: "up-0", Name: "small.bin", UploadURL: storageURL + "/up-0"}
	large := UploadResponse{ID: "up-1", Name: "large.bin", UploadURL: storageURL + "/up-1"}
	ac := &client.AlpaconClient{HTTPClient: testutil.NewNoRequestServer(t).Client(), BaseURL: testutil.StubBaseURL}

	single, err := json.Marshal(large)
	require.NoError(t, err)
	_, err = completeSingleUpload(ac, "server-id", single, strings.NewReader(""), uploadSizeLimit+1, false)
	require.ErrorIs(t, err, errPartsUnsupported)

	batch, err := json.Marshal([]any{small, large})
	require.NoError(t, err)
	results, err := completeBulkUpload(ac, "server-id", batch, func() ([]io.Reader, []int64, func(), error) {
		return []io.Reader{strings.NewReader("a"), strings.NewReader("")}, []int64{1, uploadSizeLimit + 1}, func() {}, nil
	}, false)
	require.ErrorIs(t, err, errPartsUnsupported)
	assert.Len(t, results, 2)
}

// TestUploadInterrupted is serial: it replaces the onInterrupt seam.
func TestUploadInterrupted(t *testing.T) {
	original := onInterrupt
	t.Cleanup(func() { onInterrupt = original })
	for _, tc := range []struct {
		name       string
		at         string
		nth        int
		abort      int // the server's answer to the cancellation
		wantStatus string
		answers    bool // the interrupted request still gets its answer
	}{
		{"while starting", "start", 1, 204, TransferFailed, false},
		{"while signing", "sign", 2, 204, TransferFailed, false},
		{"while sending a part", "put", 5, 204, TransferFailed, false},
		{"while the start answer is unknown to the client", "start", 1, 500, TransferFailed, false},
		{"at the trigger the server never took", "trigger", 1, 204, TransferFailed, false},
		{"at the trigger the server took", "trigger", 1, 409, TransferPending, false},
		{"at the trigger with no answer to the cancellation", "trigger", 1, 500, TransferPending, false},
		{"between triggers the server refused", "trigger", 1, 503, TransferFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := writeSource(t, "data.bin", 400)
			synctest.Test(t, func(t *testing.T) {
				var interrupt func()
				stops := 0
				onInterrupt = func(handle func()) func() {
					interrupt = handle
					return func() { stops++ }
				}
				s := &partsServer{threshold: 100, partSize: 10}
				s.intercept = func(name string, nth int, r *http.Request) (*http.Response, error) {
					switch {
					case name == tc.at && nth == tc.nth:
						if tc.answers {
							go func() { // once the client waits before the next trigger
								time.Sleep(time.Millisecond)
								interrupt()
							}()
							return answer(503, `{"code":"webftp_storage_unavailable"}`), nil
						}
						interrupt()
						<-r.Context().Done()
						return nil, r.Context().Err()
					case name == "abort":
						return answer(tc.abort, `{}`), nil
					}
					return nil, nil
				}
				start := time.Now()

				results, err := uploadPaths(t, s.client(), path)

				require.ErrorIs(t, err, errUploadInterrupted)
				assert.Equal(t, tc.wantStatus, results[0].Status)
				assert.GreaterOrEqual(t, s.count("abort"), 1)
				assert.LessOrEqual(t, time.Since(start), abortTimeout+time.Second)
				assert.Equal(t, 1, stops)
			})
		})
	}
}

// TestBatchUploadInterrupted is serial: it replaces the onInterrupt seam.
func TestBatchUploadInterrupted(t *testing.T) {
	original := onInterrupt
	t.Cleanup(func() { onInterrupt = original })
	for _, tc := range []struct {
		name, at   string
		nth        int
		abort      int
		wantStatus string
	}{
		{"while sending parts", "put", 40, 204, TransferFailed},
		{"at the trigger the server never took", "trigger", 1, 204, TransferFailed},
		{"at the trigger the server took", "trigger", 1, 409, TransferPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := writeSource(t, "a.bin", 400)
			b, _ := writeSource(t, "b.bin", 400)
			small, _ := writeSource(t, "small.bin", 20) // stored long before the interrupt
			synctest.Test(t, func(t *testing.T) {
				var interrupt func()
				onInterrupt = func(handle func()) func() {
					interrupt = handle
					return func() {}
				}
				s := &partsServer{threshold: 100, partSize: 10}
				s.intercept = func(name string, nth int, r *http.Request) (*http.Response, error) {
					switch {
					case name == tc.at && nth == tc.nth:
						interrupt()
						<-r.Context().Done()
						return nil, r.Context().Err()
					case name == "put":
						time.Sleep(time.Second) // so both files are under way
					case name == "abort":
						return answer(tc.abort, `{}`), nil
					}
					return nil, nil
				}

				results, err := uploadPaths(t, s.client(), a, b, small)

				require.ErrorIs(t, err, errUploadInterrupted)
				require.Len(t, results, 3)
				for _, result := range results {
					assert.Equal(t, tc.wantStatus, result.Status)
					require.ErrorIs(t, result.cause, errUploadInterrupted)
				}
				assert.Equal(t, 2, s.count("abort"))
			})
		})
	}
}

func TestFailedFileStopsTheLargeUploadsOfItsBatch(t *testing.T) {
	t.Parallel()
	small, _ := writeSource(t, "small.bin", 20)
	large, _ := writeSource(t, "large.bin", 4000)
	synctest.Test(t, func(t *testing.T) {
		s := &partsServer{threshold: 100, partSize: 10}
		s.intercept = func(name string, _ int, r *http.Request) (*http.Response, error) {
			switch {
			case name == "put" && r.URL.RawQuery == "":
				time.Sleep(time.Second)
				return answer(500, ""), nil
			case name == "put":
				select {
				case <-time.After(time.Minute):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			return nil, nil
		}
		start := time.Now()

		_, err := uploadPaths(t, s.client(), small, large)

		require.ErrorContains(t, err, "small.bin")
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, 1, s.count("start"))
		assert.Equal(t, 1, s.count("abort"))
		assert.Zero(t, s.count("trigger"))
	})
}

func TestUploadInterruptedAsTheServerTakesItIsPending(t *testing.T) {
	t.Parallel()
	run := newUploadRun(&client.AlpaconClient{HTTPClient: testutil.NewNoRequestServer(t).Client()}, "server-id")
	run.stopSignals = func() { run.cancel(errUploadInterrupted) } // the signal raced the trigger's answer

	err := run.finish(nil)

	require.ErrorIs(t, err, errUploadInterrupted)
	assert.True(t, isUnconfirmed(err), "%v", err)
}

func TestUploadFoldersInPartsGetTheTimeToExtract(t *testing.T) {
	t.Parallel()
	folders := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	for _, folder := range folders {
		require.NoError(t, os.Mkdir(folder, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(folder, "f.txt"), []byte("abc"), 0600))
	}
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d folders", count), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				s := &partsServer{threshold: 10, partSize: 64}
				s.intercept = func(name string, _ int, _ *http.Request) (*http.Response, error) {
					if name == "status" && time.Since(start) < partsPollTimeout(1, true)-10*time.Minute {
						return answer(200, `{"success":null}`), nil
					}
					return nil, nil
				}
				results, err := UploadFolder(s.client(), folders[:count], "my-server:/remote/", "", "", false, "")
				require.NoError(t, err)
				for _, result := range results {
					assert.Equal(t, TransferCompleted, result.Status)
				}
				assert.Equal(t, true, s.create["multipart"])
				assert.Equal(t, count, s.count("start"))
			})
		})
	}
}

func TestUploadPartWhoseAnswerNeverComes(t *testing.T) {
	t.Parallel()
	path, _ := writeSource(t, "data.bin", 100)
	synctest.Test(t, func(t *testing.T) {
		s := &partsServer{threshold: 100, partSize: 10}
		var waited time.Duration
		s.intercept = failPart("3", 1, func(r *http.Request) (*http.Response, error) {
			start := time.Now()
			_, _ = io.ReadAll(r.Body)
			<-r.Context().Done()
			waited = time.Since(start)
			assert.Equal(t, errPartUnanswered, context.Cause(r.Context()))
			return nil, r.Context().Err()
		})
		_, err := uploadPaths(t, s.client(), path)
		require.NoError(t, err)
		assert.Equal(t, partAnswerTimeout, waited)
	})
}

func TestPartsPollTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		size  int64
		unzip bool
		want  time.Duration
	}{
		{1, false, time.Hour + partsSettleTime},
		{18_874_368_000, false, time.Hour + partsSettleTime},
		{18_874_368_001, false, 3601*time.Second + partsSettleTime},
		{50_000_000_000, false, 9537*time.Second + partsSettleTime},
		{50_000_000_000, true, 9537*time.Second + time.Hour + partsSettleTime},
	} {
		t.Run(fmt.Sprintf("%d bytes unzip %t", tc.size, tc.unzip), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, partsPollTimeout(tc.size, tc.unzip))
		})
	}
}

func TestPartsResultWaitRidesThroughALostConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outage  time.Duration
		coded   bool
		pending bool
	}{
		{"four minutes", 4 * time.Minute, false, false},
		{"four minutes of storage errors", 4 * time.Minute, true, false},
		{"an hour", time.Hour, false, true},
		{"four minutes after throttling", 4 * time.Minute, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch elapsed := time.Since(start); {
					case tc.name == "four minutes after throttling" && elapsed > 79*time.Minute && elapsed <= 80*time.Minute:
						return nil, errors.New("network is unreachable")
					case tc.name == "four minutes after throttling" && elapsed > 80*time.Minute && elapsed < 90*time.Minute:
						return answer(429, `{}`), nil
					case elapsed < 90*time.Minute:
						return answer(200, `{"success":null}`), nil
					case elapsed < 90*time.Minute+tc.outage:
						if tc.coded {
							return answer(503, `{"code":"webftp_storage_unavailable"}`), nil
						}
						return nil, errors.New("network is unreachable")
					default:
						return answer(200, `{"success":true}`), nil
					}
				})}}
				status, err := pollTransfer(ac, "server-id", partsTransfer, testPathID(t, "id"), partsPollTimeout(1, false), time.Time{}, nil)
				if tc.pending {
					assert.True(t, isUnconfirmed(err), "%v", err)
					assert.Less(t, time.Since(start), 97*time.Minute)
					return
				}
				require.NoError(t, err)
				assert.True(t, *status.Success)
			})
		})
	}
}

func TestUploadFolderOverTheLimitSendsNoCreate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a file this size is not sparse by default")
	}
	folder := t.TempDir()
	f, err := os.Create(filepath.Join(folder, "data.bin"))
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxFolder.Bytes+1))
	require.NoError(t, f.Close())
	s := &partsServer{threshold: 100, partSize: 10}

	_, err = UploadFolder(s.client(), []string{folder}, "my-server:/remote/", "", "", false, "")

	require.ErrorContains(t, err, "holds more than 50 GiB (53687091200 bytes)")
	assert.Zero(t, s.count("create"))
}

func TestOnlyCpAsksForUploadsInParts(t *testing.T) {
	t.Parallel()
	path, content := writeSource(t, "abc.txt", 200)
	for name, upload := range map[string]func(*client.AlpaconClient) error{
		"edit": func(ac *client.AlpaconClient) error {
			return UploadLocalFileAs(ac, path, "my-server", "/tmp/abc.txt", "", "", "")
		},
		"exec": func(ac *client.AlpaconClient) error {
			_, err := UploadContentAs(ac, "my-server", "/tmp/abc.txt", content, "", "", "", true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &partsServer{partSize: 10}
			require.NoError(t, upload(s.client()))
			assert.Equal(t, "abc.txt", s.create["name"])
			assert.NotContains(t, s.create, "multipart")
		})
	}
}

func TestRunStepEndsWithTheRunDuringAnMFAWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		run := newUploadRun(&client.AlpaconClient{}, "server-id")
		release := make(chan struct{})
		go func() {
			time.Sleep(time.Second)
			run.cancel(errUploadInterrupted)
		}()
		err := run.step(func() error { <-release; return nil })
		close(release)
		require.ErrorIs(t, err, errUploadInterrupted)
		assert.ErrorIs(t, context.Cause(run.ctx), errUploadInterrupted)
	})
}
