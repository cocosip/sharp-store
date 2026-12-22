package aliyun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	store "github.com/cocosip/sharp-store"
)

func TestBackendValidatesConfig(t *testing.T) {
	backends := store.NewBackendRegistry(New())
	if err := backends.ValidateConfig(context.Background(), Name, nil); err == nil {
		t.Fatal("ValidateConfig() error = nil")
	}
	if err := backends.ValidateConfig(context.Background(), Name, map[string]string{EndpointKey: "https://oss.example.test", BucketKey: "archive", AccessKeyIDKey: "access", AccessKeySecretKey: "secret"}); err != nil {
		t.Fatalf("ValidateConfig() error = %v", err)
	}
	if err := backends.ValidateConfig(context.Background(), Name, map[string]string{
		EndpointKey: "https://oss.example.test", BucketKey: "archive",
		AccessKeyIDKey: "access", AccessKeySecretKey: "secret",
		CreateBucketIfNotExistsKey: "sometimes",
	}); err == nil {
		t.Fatal("ValidateConfig() error = nil for invalid create_bucket_if_not_exists")
	}
}

func TestBackendConfigOptionsMatchAliyunSDK(t *testing.T) {
	want := []string{EndpointKey, BucketKey, AccessKeyIDKey, AccessKeySecretKey, CreateBucketIfNotExistsKey}
	options := New().(store.BackendDescriptor).ConfigOptions()
	got := make([]string, len(options))
	for i := range options {
		got[i] = options[i].Name
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ConfigOptions() = %#v, want %#v", got, want)
	}
}

func TestBackendSaveCreatesMissingBucketWhenConfigured(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>")
		case r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	_, err := New().Save(context.Background(), store.SaveRequest{
		FileRequest: store.FileRequest{
			Config: store.ContainerConfig{Values: map[string]string{
				EndpointKey: server.URL, BucketKey: "archive",
				AccessKeyIDKey: "access", AccessKeySecretKey: "secret",
				CreateBucketIfNotExistsKey: "true",
			}},
			FileID: "file", Key: "tenant/file.txt",
		},
		Body: bytes.NewBufferString("content"),
	})
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	want := []string{"GET /", "PUT /archive/", "PUT /archive/tenant/file.txt"}
	if !slices.Equal(requests, want) {
		t.Fatalf("requests = %#v, want %#v", requests, want)
	}
}

func TestBackendHonorsObjectContractAgainstLocalEndpoint(t *testing.T) {
	objects := make(map[string][]byte)
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const objectPath = "/archive/tenant-a/instance.dcm"
		if r.URL.Path != objectPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			if _, exists := objects[r.URL.Path]; exists && r.Header.Get("x-oss-forbid-overwrite") == "true" {
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set("x-ms-error-code", "FileAlreadyExists")
				w.Header().Set("x-obs-error-code", "FileAlreadyExists")
				w.WriteHeader(409)
				_, _ = io.WriteString(w, "<Error><Code>FileAlreadyExists</Code><Message>exists</Message></Error>")
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			objects[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			if _, ok := objects[r.URL.Path]; !ok {
				writeOSSError(w)
			}
		case http.MethodGet:
			body, ok := objects[r.URL.Path]
			if !ok {
				writeOSSError(w)
				return
			}
			_, _ = w.Write(body)
		case http.MethodDelete:
			if _, ok := objects[r.URL.Path]; !ok {
				writeOSSError(w)
				return
			}
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	backend := New()
	request := store.SaveRequest{
		FileRequest: store.FileRequest{
			Config: store.ContainerConfig{Values: map[string]string{
				EndpointKey:        server.URL,
				BucketKey:          "archive",
				AccessKeyIDKey:     "access",
				AccessKeySecretKey: "secret",
			}},
			FileID: "instance",
			Key:    "tenant-a/instance.dcm",
		},
		Body: bytes.NewBufferString("pixel-data"),
	}
	if _, err := backend.Save(context.Background(), request); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	exists, err := backend.Exists(context.Background(), request.FileRequest)
	if err != nil || !exists {
		t.Fatalf("Exists() = (%t, %v), want (true, nil)", exists, err)
	}
	reader, err := backend.GetOrNil(context.Background(), request.FileRequest)
	if err != nil || reader == nil {
		t.Fatalf("GetOrNil() = (%v, %v), want reader", reader, err)
	}
	content, err := io.ReadAll(reader)
	if closeErr := reader.Close(); err == nil {
		err = closeErr
	}
	if err != nil || string(content) != "pixel-data" {
		t.Fatalf("GetOrNil() content = %q, error = %v", content, err)
	}
	if _, err := backend.Save(context.Background(), request); !errors.Is(err, store.ErrFileExists) {
		t.Fatalf("second Save() error = %v, want ErrFileExists", err)
	}
	destination := filepath.Join(t.TempDir(), "downloaded.dcm")
	downloaded, err := backend.Download(context.Background(), store.DownloadRequest{
		FileRequest: request.FileRequest,
		Destination: destination,
	})
	if err != nil || !downloaded {
		t.Fatalf("Download() = (%t, %v), want (true, nil)", downloaded, err)
	}
	content, err = os.ReadFile(destination)
	if err != nil || string(content) != "pixel-data" {
		t.Fatalf("downloaded content = %q, error = %v", content, err)
	}
	accessURL, err := backend.AccessURL(context.Background(), store.AccessURLRequest{FileRequest: request.FileRequest})
	if err != nil {
		t.Fatalf("AccessURL() error = %v", err)
	}
	parsed, err := url.Parse(accessURL)
	if err != nil || parsed.Query().Get("OSSAccessKeyId") != "access" || parsed.Query().Get("Signature") == "" {
		t.Fatalf("AccessURL() = %q, error = %v, want signed OSS URL", accessURL, err)
	}
	deleted, err := backend.Delete(context.Background(), request.FileRequest)
	if err != nil || !deleted {
		t.Fatalf("Delete() = (%t, %v), want (true, nil)", deleted, err)
	}
	reader, err = backend.GetOrNil(context.Background(), request.FileRequest)
	if err != nil || reader != nil {
		if reader != nil {
			defer func() { _ = reader.Close() }()
		}
		t.Fatalf("GetOrNil() after Delete = (%v, %v), want (nil, nil)", reader, err)
	}
	if _, err := backend.AccessURL(context.Background(), store.AccessURLRequest{FileRequest: request.FileRequest, CheckExists: true}); !errors.Is(err, store.ErrFileNotFound) {
		t.Fatalf("AccessURL() for missing object error = %v, want ErrFileNotFound", err)
	}
}

func TestBackendOperationsHonorCanceledContext(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "downloaded.dcm")
	operations := []struct {
		name string
		run  func(ctx context.Context, backend store.Backend, values store.ContainerConfig) error
	}{
		{name: "Exists", run: func(ctx context.Context, backend store.Backend, values store.ContainerConfig) error {
			_, err := backend.Exists(ctx, store.FileRequest{Config: values, Key: "tenant/file.txt"})
			return err
		}},
		{name: "Delete", run: func(ctx context.Context, backend store.Backend, values store.ContainerConfig) error {
			_, err := backend.Delete(ctx, store.FileRequest{Config: values, Key: "tenant/file.txt"})
			return err
		}},
		{name: "GetOrNil", run: func(ctx context.Context, backend store.Backend, values store.ContainerConfig) error {
			_, err := backend.GetOrNil(ctx, store.FileRequest{Config: values, Key: "tenant/file.txt"})
			return err
		}},
		{name: "Download", run: func(ctx context.Context, backend store.Backend, values store.ContainerConfig) error {
			_, err := backend.Download(ctx, store.DownloadRequest{
				FileRequest: store.FileRequest{Config: values, Key: "tenant/file.txt"},
				Destination: destination,
			})
			return err
		}},
	}

	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			started := make(chan struct{})
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				// The SDK turns the 404 into a normal "not found" result even
				// though the request's context has already been canceled.
				<-r.Context().Done()
				body := []byte("<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>")
				return &http.Response{
					StatusCode:    http.StatusNotFound,
					Status:        "404 Not Found",
					Proto:         "HTTP/1.1",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        http.Header{"Content-Type": []string{"application/xml"}},
					Body:          io.NopCloser(bytes.NewReader(body)),
					ContentLength: int64(len(body)),
					Request:       r,
				}, nil
			})
			client, err := oss.New("http://oss.example.test", "access", "secret", oss.HTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatalf("oss.New() error = %v", err)
			}
			values := store.ContainerConfig{Values: map[string]string{
				EndpointKey:        "http://oss.example.test",
				BucketKey:          "archive",
				AccessKeyIDKey:     "access",
				AccessKeySecretKey: "secret",
			}}
			backend := &Backend{}
			backend.clients.Store(clientKey{endpoint: "http://oss.example.test", accessKeyID: "access", accessKeySecret: "secret"}, client)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- operation.run(ctx, backend, values) }()
			<-started
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("%s() with canceled context error = %v, want context.Canceled", operation.name, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func writeOSSError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("<Error><Code>NoSuchKey</Code><Message>not found</Message><RequestId>local</RequestId><HostId>local</HostId></Error>"))
}
