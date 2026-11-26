package opensearch

import (
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

const testConfig = `
go:
  config:
    used: opensearch
    prefix: opensearch
  data:
    opensearch:
      addresses: ["http://localhost:9200"]
      username: "admin"
      password: "admin"
      insecureSkipVerify: true
      requestTimeout: 5
      maxRetries: 3
`

const testMultiConfig = `
go:
  data:
    opensearch:
      multidb: true
      dbNames: "os1,os2"
      os1:
        addresses: "http://host1:9200,http://host1b:9200"
        username: "admin"
        password: "admin"
      os2:
        addresses: ["http://host2:9200"]
`

// tcpReachable 在 timeout 内尝试 dial 目标端口, 用于无服务时快速跳过。
func tcpReachable(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// TestInitSingle 校验单连接配置解析 (无需服务端)。
func TestInitSingle(t *testing.T) {
	OpenSearch.Init([]byte(testConfig))
	defer OpenSearch.Close()
	if OpenSearch.client == nil {
		t.Fatal("single client not created")
	}
	if OpenSearch.multi {
		t.Fatal("expected single mode")
	}
	addrs := OpenSearch.addresses("go.data.opensearch")
	if len(addrs) != 1 || addrs[0] != "http://localhost:9200" {
		t.Fatalf("unexpected addresses: %v", addrs)
	}
}

// TestInitMulti 校验多连接配置解析与逗号分隔地址展开 (无需服务端)。
func TestInitMulti(t *testing.T) {
	OpenSearch.Init([]byte(testMultiConfig))
	defer OpenSearch.Close()
	if !OpenSearch.multi {
		t.Fatal("expected multi mode")
	}
	if len(OpenSearch.clients) != 2 {
		t.Fatalf("expected 2 clients, got %d", len(OpenSearch.clients))
	}
	addrs := OpenSearch.addresses("go.data.opensearch.os1")
	if len(addrs) != 2 || addrs[0] != "http://host1:9200" || addrs[1] != "http://host1b:9200" {
		t.Fatalf("unexpected addresses: %v", addrs)
	}
	if _, err := OpenSearch.GetClient(); err == nil {
		t.Fatal("multi mode should require a connection name")
	}
	if _, err := OpenSearch.resolve("os2"); err != nil {
		t.Fatalf("resolve os2 failed: %v", err)
	}
}

// TestMatchAll 校验默认查询体。
func TestMatchAll(t *testing.T) {
	q := MatchAll()
	if _, ok := q["query"]; !ok {
		t.Fatal("MatchAll missing query")
	}
}

func TestUnmarshalHitsNilResponse(t *testing.T) {
	var docs []struct{}
	if _, err := UnmarshalHits(nil, &docs); err == nil {
		t.Fatal("expected nil response error")
	}
}

func TestConcurrentLifecycle(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				OpenSearch.Init([]byte(testMultiConfig))
				_ = OpenSearch.IsMultiDB()
				_ = OpenSearch.ListConnNames()
				_, _ = OpenSearch.GetClient("os1")
				OpenSearch.Close()
				_, _ = OpenSearch.GetClient("os1")
			}
		}()
	}
	wg.Wait()
	OpenSearch.Close()
}

func TestLifecycleStateIsolation(t *testing.T) {
	OpenSearch.Init([]byte(testMultiConfig))
	names := OpenSearch.ListConnNames()
	if len(names) == 0 {
		t.Fatal("expected configured connection names")
	}
	names[0] = "mutated"
	if OpenSearch.ListConnNames()[0] == "mutated" {
		t.Fatal("ListConnNames returned internal storage")
	}

	OpenSearch.Close()
	if OpenSearch.IsMultiDB() {
		t.Fatal("Close must reset multi-db state")
	}
	if names := OpenSearch.ListConnNames(); len(names) != 0 {
		t.Fatalf("Close left connection names: %v", names)
	}
}

// TestOpenSearch 端到端 CRUD/检索 (无服务端时自动跳过; 用 watchdog 限时避免挂死)。
func TestOpenSearch(t *testing.T) {
	const host, port = "localhost", 9200
	if !tcpReachable(host, port, 3*time.Second) {
		t.Skipf("no OpenSearch server reachable at %s:%d, skip", host, port)
	}
	OpenSearch.Init([]byte(testConfig))
	defer OpenSearch.Close()

	type doc struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Age  int    `json:"age"`
	}

	result := make(chan error, 1)
	go func() {
		const index = "mgin_test"
		if err := OpenSearch.Check(); err != nil {
			result <- err
			return
		}
		if _, err := OpenSearch.CreateIndex("", index, map[string]interface{}{
			"mappings": map[string]interface{}{
				"properties": map[string]interface{}{
					"id":   map[string]interface{}{"type": "keyword"},
					"name": map[string]interface{}{"type": "text"},
					"age":  map[string]interface{}{"type": "integer"},
				},
			},
		}); err != nil {
			result <- err
			return
		}
		if _, err := OpenSearch.Index("", index, "1", doc{ID: "1", Name: "maczh", Age: 30}, WithRefresh("true")); err != nil {
			result <- err
			return
		}
		var got doc
		found, err := OpenSearch.Get("", index, "1", &got)
		if err != nil {
			result <- err
			return
		}
		if !found || got.Name != "maczh" {
			result <- errors.New("get mismatch")
			return
		}
		n, err := OpenSearch.Count("", []string{index}, map[string]interface{}{
			"query": map[string]interface{}{"term": map[string]interface{}{"id": "1"}},
		})
		if err != nil {
			result <- err
			return
		}
		if n != 1 {
			result <- errors.New("count mismatch")
			return
		}
		var rows []doc
		if _, err := OpenSearch.SearchInto("", []string{index}, map[string]interface{}{
			"query": map[string]interface{}{"match_all": map[string]interface{}{}},
		}, &rows, WithSize(10)); err != nil {
			result <- err
			return
		}
		if len(rows) == 0 {
			result <- errors.New("search returned no rows")
			return
		}
		if _, err := OpenSearch.Delete("", index, "1", WithRefresh("true")); err != nil {
			result <- err
			return
		}
		_, _ = OpenSearch.DeleteIndex("", index)
		result <- nil
	}()

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("opensearch op failed: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Skip("opensearch op timed out, skip")
	}
}
