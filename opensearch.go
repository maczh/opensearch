package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
	osgo "github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/sadlil/gologger"
)

// OpenSearch 是基于官方 opensearch-go/v4 的 MGIN Apache OpenSearch 插件。
// 支持单连接与多连接, 提供文档 CRUD、批量写入、DSL 检索、聚合、索引管理与集群健康检查。
type openSearch struct {
	mu       sync.RWMutex
	checkMu  sync.Mutex
	client   *opensearchapi.Client
	clients  map[string]*opensearchapi.Client
	multi    bool
	conf     *koanf.Koanf
	confData []byte
	conns    []string
}

// OpenSearch 全局插件实例。用法: app.MGin.UsePlugin("opensearch", opensearch.OpenSearch)
var OpenSearch = &openSearch{}

var logger = gologger.GetLogger()

// Init 解析 koanf 配置(go.data.opensearch*), 创建单连接或多连接客户端。
func (m *openSearch) Init(opensearchConfigData []byte) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	m.init(opensearchConfigData)
}

// init 在生命周期锁已持有时初始化连接。
func (m *openSearch) init(opensearchConfigData []byte) {
	if len(opensearchConfigData) == 0 {
		logger.Error("OpenSearch 配置为空")
		return
	}
	conf := koanf.New(".")
	if err := conf.Load(rawbytes.Provider(opensearchConfigData), yaml.Parser()); err != nil {
		logger.Error("OpenSearch 配置格式解析错误: " + err.Error())
		return
	}
	multi := conf.Exists("go.data.opensearch.multidb") && conf.Bool("go.data.opensearch.multidb")
	var client *opensearchapi.Client
	clients := make(map[string]*opensearchapi.Client)
	conns := make([]string, 0)
	if multi {
		names := strings.Split(conf.String("go.data.opensearch.dbNames"), ",")
		for _, name := range names {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			cli, err := newClient(conf, "go.data.opensearch."+name)
			if err != nil {
				logger.Error(name + " opensearch 客户端创建失败: " + err.Error())
				continue
			}
			clients[name] = cli
			conns = append(conns, name)
		}
	} else {
		var err error
		client, err = newClient(conf, "go.data.opensearch")
		if err != nil {
			logger.Error("OpenSearch 客户端创建失败: " + err.Error())
			return
		}
	}
	m.mu.Lock()
	oldClient, oldClients := m.client, m.clients
	m.client, m.clients, m.multi, m.conf, m.confData, m.conns = client, clients, multi, conf, append([]byte(nil), opensearchConfigData...), conns
	m.mu.Unlock()
	closeClient(oldClient)
	closeClients(oldClients)
}

func newClient(conf *koanf.Koanf, prefix string) (*opensearchapi.Client, error) {
	if conf == nil {
		return nil, errors.New("opensearch: configuration is not initialized")
	}
	cfg := osgo.Config{
		Addresses:           addresses(conf, prefix),
		Username:            conf.String(prefix + ".username"),
		Password:            conf.String(prefix + ".password"),
		InsecureSkipVerify:  conf.Bool(prefix + ".insecureSkipVerify"),
		CompressRequestBody: conf.Bool(prefix + ".compressRequestBody"),
		DisableRetry:        conf.Bool(prefix + ".disableRetry"),
	}
	if to := conf.Int(prefix + ".requestTimeout"); to > 0 {
		cfg.RequestTimeout = time.Duration(to) * time.Second
	}
	if mr := conf.Int(prefix + ".maxRetries"); mr > 0 {
		cfg.MaxRetries = mr
	}
	if d := conf.Int(prefix + ".discoverNodesInterval"); d > 0 {
		cfg.DiscoverNodesInterval = time.Duration(d) * time.Second
	}
	if f := conf.String(prefix + ".cacertFile"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			cfg.CACert = b
		} else {
			logger.Error("读取 cacertFile 失败: " + err.Error())
		}
	} else if pem := conf.String(prefix + ".cacert"); pem != "" {
		cfg.CACert = []byte(pem)
	}
	if h := conf.Get(prefix + ".headers"); h != nil {
		if hm, ok := h.(map[string]interface{}); ok && len(hm) > 0 {
			hdr := http.Header{}
			for k, v := range hm {
				hdr.Set(k, fmt.Sprintf("%v", v))
			}
			cfg.Header = hdr
		}
	}
	return opensearchapi.NewClient(opensearchapi.Config{Client: cfg})
}

// addresses 读取节点地址, 支持列表或逗号分隔字符串, 缺省 http://localhost:9200。
func (m *openSearch) addresses(prefix string) []string {
	m.mu.RLock()
	conf := m.conf
	m.mu.RUnlock()
	return addresses(conf, prefix)
}

func addresses(conf *koanf.Koanf, prefix string) []string {
	if conf == nil {
		return []string{"http://localhost:9200"}
	}
	raw := conf.Strings(prefix + ".addresses")
	if len(raw) == 0 {
		if s := conf.String(prefix + ".addresses"); s != "" {
			raw = []string{s}
		}
	}
	out := make([]string, 0, len(raw))
	for _, a := range raw {
		for _, p := range strings.Split(a, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	if len(out) == 0 {
		out = []string{"http://localhost:9200"}
	}
	return out
}

// Close 关闭所有连接。
func (m *openSearch) Close() {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()

	m.mu.Lock()
	client, clients := m.client, m.clients
	m.client, m.clients, m.conns, m.conf, m.confData = nil, nil, nil, nil, nil
	m.multi = false
	m.mu.Unlock()
	closeClient(client)
	closeClients(clients)
}

func closeClient(cli *opensearchapi.Client) {
	if cli != nil && cli.Client != nil {
		if err := cli.Client.Close(); err != nil {
			logger.Error("关闭 OpenSearch 客户端失败: " + err.Error())
		}
	}
}

func closeClients(clients map[string]*opensearchapi.Client) {
	for _, cli := range clients {
		closeClient(cli)
	}
}

// Check 健康检查; 任一连接失败则重建所有连接。
func (m *openSearch) Check() error {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.mu.RLock()
	multi, client, clients, confData := m.multi, m.client, m.clients, append([]byte(nil), m.confData...)
	m.mu.RUnlock()
	if multi {
		healthy := len(clients) > 0
		for _, cli := range clients {
			if cli == nil {
				healthy = false
				break
			}
			if _, err := cli.Info(ctx, &opensearchapi.InfoReq{}); err != nil {
				healthy = false
				break
			}
		}
		if !healthy {
			m.init(confData)
			m.mu.RLock()
			connected := len(m.clients) > 0
			m.mu.RUnlock()
			if !connected {
				return errors.New("opensearch connection error")
			}
		}
		return nil
	}
	if client == nil {
		m.init(confData)
		m.mu.RLock()
		client = m.client
		m.mu.RUnlock()
	}
	if client == nil {
		return errors.New("opensearch connection error")
	}
	if _, err := client.Info(ctx, &opensearchapi.InfoReq{}); err != nil {
		m.init(confData)
		m.mu.RLock()
		client = m.client
		m.mu.RUnlock()
		if client == nil {
			return errors.New("opensearch connection error")
		}
		if _, err := client.Info(ctx, &opensearchapi.InfoReq{}); err != nil {
			return errors.New("opensearch connection error")
		}
	}
	return nil
}

// resolve 按 tag 选择连接 (多连接模式下 tag 为连接名)。
func (m *openSearch) resolve(tag ...string) (*opensearchapi.Client, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.multi {
		name := ""
		if len(tag) > 0 {
			name = tag[0]
		}
		if name == "" {
			return nil, errors.New("multi opensearch must specify a connection name")
		}
		cli, ok := m.clients[name]
		if !ok || cli == nil {
			return nil, errors.New(name + " opensearch connection not found")
		}
		return cli, nil
	}
	if m.client == nil {
		return nil, errors.New("opensearch not connected")
	}
	return m.client, nil
}

// GetClient 返回底层 opensearchapi.Client (单连接不传参; 多连接传连接名)。
func (m *openSearch) GetClient(tag ...string) (*opensearchapi.Client, error) {
	return m.resolve(tag...)
}

// Client 同 GetClient, 用于逃逸到原始 API 客户端。
func (m *openSearch) Client(tag ...string) (*opensearchapi.Client, error) {
	return m.resolve(tag...)
}

// IsMultiDB 是否多连接模式。
func (m *openSearch) IsMultiDB() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.multi
}

// ListConnNames 返回多连接模式下的连接名列表。
func (m *openSearch) ListConnNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.conns...)
}

// Ping 探测服务可用性。
func (m *openSearch) Ping(tag ...string) error {
	cli, err := m.resolve(tag...)
	if err != nil {
		return err
	}
	resp, err := cli.Ping(context.Background(), &opensearchapi.PingReq{})
	if err != nil {
		return err
	}
	if resp != nil && resp.IsError() {
		return fmt.Errorf("opensearch ping status: %s", resp.Status())
	}
	return nil
}

// Info 返回集群/节点基础信息。
func (m *openSearch) Info(tag ...string) (*opensearchapi.InfoResp, error) {
	cli, err := m.resolve(tag...)
	if err != nil {
		return nil, err
	}
	return cli.Info(context.Background(), &opensearchapi.InfoReq{})
}

// Health 返回集群健康状态 (可指定索引)。
func (m *openSearch) Health(tag string, indices ...string) (*opensearchapi.ClusterHealthResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	return cli.Cluster.Health(context.Background(), &opensearchapi.ClusterHealthReq{Indices: indices})
}

// ============================================================================
// 文档 CRUD
// ============================================================================

// DocOption 文档级可选参数。
type DocOption func(*docOptions)

type docOptions struct {
	refresh string
	routing string
	timeout time.Duration
}

// WithRefresh 设置 refresh 策略 ("true"/"false"/"wait_for")。
func WithRefresh(v string) DocOption { return func(o *docOptions) { o.refresh = v } }

// WithRouting 设置 routing。
func WithRouting(v string) DocOption { return func(o *docOptions) { o.routing = v } }

// WithTimeout 设置请求超时。
func WithTimeout(d time.Duration) DocOption { return func(o *docOptions) { o.timeout = d } }

func applyDocOptions(opts []DocOption) docOptions {
	o := docOptions{}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// Index 写入/替换文档 (PUT /<index>/_doc/<id>, 同 id 覆盖)。
func (m *openSearch) Index(tag, index, docID string, doc interface{}, opts ...DocOption) (*opensearchapi.IndexResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	body, err := toReader(doc)
	if err != nil {
		return nil, err
	}
	o := applyDocOptions(opts)
	req := opensearchapi.IndexReq{Index: index, DocumentID: docID, Body: body}
	req.Params.Refresh = o.refresh
	req.Params.Routing = o.routing
	req.Params.Timeout = o.timeout
	return cli.Index(context.Background(), req)
}

// Create 新建文档 (POST /<index>/_create/<id>, 已存在则报错)。
func (m *openSearch) Create(tag, index, docID string, doc interface{}, opts ...DocOption) (*opensearchapi.DocumentCreateResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	body, err := toReader(doc)
	if err != nil {
		return nil, err
	}
	o := applyDocOptions(opts)
	req := opensearchapi.DocumentCreateReq{Index: index, DocumentID: docID, Body: body}
	req.Params.Refresh = o.refresh
	req.Params.Routing = o.routing
	req.Params.Timeout = o.timeout
	return cli.Document.Create(context.Background(), req)
}

// Get 读取文档并按 JSON 反序列化到 out; 返回文档是否存在。
func (m *openSearch) Get(tag, index, docID string, out interface{}) (bool, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return false, err
	}
	resp, err := cli.Document.Get(context.Background(), opensearchapi.DocumentGetReq{Index: index, DocumentID: docID})
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, errors.New("opensearch: document get response is nil")
	}
	if !resp.Found {
		return false, nil
	}
	if out != nil && len(resp.Source) > 0 {
		if err := json.Unmarshal(resp.Source, out); err != nil {
			return true, err
		}
	}
	return true, nil
}

// GetSource 读取文档原始 JSON _source。
func (m *openSearch) GetSource(tag, index, docID string) (json.RawMessage, bool, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, false, err
	}
	resp, err := cli.Document.Get(context.Background(), opensearchapi.DocumentGetReq{Index: index, DocumentID: docID})
	if err != nil {
		return nil, false, err
	}
	if resp == nil {
		return nil, false, errors.New("opensearch: document get response is nil")
	}
	if !resp.Found {
		return nil, false, nil
	}
	return resp.Source, true, nil
}

// Update 局部更新文档 (doc 作为 {"doc": ...} 提交)。
func (m *openSearch) Update(tag, index, docID string, doc interface{}, opts ...DocOption) (*opensearchapi.UpdateResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	body, err := toReader(map[string]interface{}{"doc": doc})
	if err != nil {
		return nil, err
	}
	o := applyDocOptions(opts)
	req := opensearchapi.UpdateReq{Index: index, DocumentID: docID, Body: body}
	req.Params.Refresh = o.refresh
	req.Params.Routing = o.routing
	req.Params.Timeout = o.timeout
	return cli.Update(context.Background(), req)
}

// Delete 删除文档。
func (m *openSearch) Delete(tag, index, docID string, opts ...DocOption) (*opensearchapi.DocumentDeleteResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	o := applyDocOptions(opts)
	req := opensearchapi.DocumentDeleteReq{Index: index, DocumentID: docID}
	req.Params.Refresh = o.refresh
	req.Params.Routing = o.routing
	req.Params.Timeout = o.timeout
	return cli.Document.Delete(context.Background(), req)
}

// DeleteByQuery 按 DSL 条件删除文档。
func (m *openSearch) DeleteByQuery(tag string, indices []string, query interface{}) (*opensearchapi.DocumentDeleteByQueryResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	q := query
	if q == nil {
		q = MatchAll()
	}
	body, err := toReader(q)
	if err != nil {
		return nil, err
	}
	req := opensearchapi.DocumentDeleteByQueryReq{Indices: indices, Body: body}
	return cli.Document.DeleteByQuery(context.Background(), req)
}

// Bulk 批量写入, actions 为 NDJSON 动作序列 (如 {"index":{"_index":"x","_id":"1"}}, 文档, ...)。
func (m *openSearch) Bulk(tag string, actions []interface{}, opts ...DocOption) (*opensearchapi.BulkResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	if len(actions) == 0 {
		return nil, errors.New("opensearch: bulk actions is empty")
	}
	var buf bytes.Buffer
	for _, a := range actions {
		b, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	o := applyDocOptions(opts)
	req := opensearchapi.BulkReq{Body: bytes.NewReader(buf.Bytes())}
	req.Params.Refresh = o.refresh
	req.Params.Routing = o.routing
	req.Params.Timeout = o.timeout
	return cli.Bulk(context.Background(), req)
}

// ============================================================================
// 查询 / 聚合
// ============================================================================

// SearchOption 检索可选参数。
type SearchOption func(*searchOptions)

type searchOptions struct {
	from           *int
	size           *int
	sort           []string
	trackTotalHits interface{}
}

// WithFrom 设置分页起始。
func WithFrom(n int) SearchOption { return func(o *searchOptions) { o.from = &n } }

// WithSize 设置返回条数。
func WithSize(n int) SearchOption { return func(o *searchOptions) { o.size = &n } }

// WithSortBy 设置排序字段 (如 "_score:desc"、"createTime:desc")。
func WithSortBy(cols ...string) SearchOption { return func(o *searchOptions) { o.sort = cols } }

// WithTrackTotalHits 设置 total hits 统计方式 (true / false / 整数)。
func WithTrackTotalHits(v interface{}) SearchOption {
	return func(o *searchOptions) { o.trackTotalHits = v }
}

func applySearchOptions(opts []SearchOption) searchOptions {
	o := searchOptions{}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// Search 执行 DSL 检索, 返回原始响应 (query 为 nil 时退化为 match_all)。
func (m *openSearch) Search(tag string, indices []string, query interface{}, opts ...SearchOption) (*opensearchapi.SearchResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	q := query
	if q == nil {
		q = MatchAll()
	}
	body, err := toReader(q)
	if err != nil {
		return nil, err
	}
	o := applySearchOptions(opts)
	req := opensearchapi.SearchReq{Indices: indices, Body: body}
	if o.from != nil {
		req.Params.From = o.from
	}
	if o.size != nil {
		req.Params.Size = o.size
	}
	if len(o.sort) > 0 {
		req.Params.Sort = o.sort
	}
	if o.trackTotalHits != nil {
		req.Params.TrackTotalHits = o.trackTotalHits
	}
	return cli.Search(context.Background(), &req)
}

// SearchInto 执行检索并把命中的 _source 反序列化到切片 out (如 *[]MyDoc)。
func (m *openSearch) SearchInto(tag string, indices []string, query interface{}, out interface{}, opts ...SearchOption) (int64, error) {
	resp, err := m.Search(tag, indices, query, opts...)
	if err != nil {
		return 0, err
	}
	return UnmarshalHits(resp, out)
}

// UnmarshalHits 将检索命中的 _source 反序列化到切片 out, 返回解析条数。
func UnmarshalHits(resp *opensearchapi.SearchResp, out interface{}) (int64, error) {
	if resp == nil {
		return 0, errors.New("opensearch: search response is nil")
	}
	rv := reflect.ValueOf(out)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return 0, errors.New("opensearch: out must be a non-nil pointer to slice")
	}
	sliceVal := rv.Elem()
	if sliceVal.Kind() != reflect.Slice {
		return 0, errors.New("opensearch: out must be a pointer to slice")
	}
	elemType := sliceVal.Type().Elem()
	for _, hit := range resp.Hits.Hits {
		if len(hit.Source) == 0 {
			continue
		}
		if elemType.Kind() == reflect.Ptr {
			elem := reflect.New(elemType.Elem())
			if err := json.Unmarshal(hit.Source, elem.Interface()); err != nil {
				return 0, err
			}
			sliceVal.Set(reflect.Append(sliceVal, elem))
		} else {
			elem := reflect.New(elemType)
			if err := json.Unmarshal(hit.Source, elem.Interface()); err != nil {
				return 0, err
			}
			sliceVal.Set(reflect.Append(sliceVal, elem.Elem()))
		}
	}
	return int64(len(resp.Hits.Hits)), nil
}

// Count 按条件统计文档数 (query 为 nil 时退化为 match_all)。
func (m *openSearch) Count(tag string, indices []string, query interface{}) (int, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return 0, err
	}
	q := query
	if q == nil {
		q = MatchAll()
	}
	body, err := toReader(q)
	if err != nil {
		return 0, err
	}
	resp, err := cli.Indices.Count(context.Background(), &opensearchapi.IndicesCountReq{Indices: indices, Body: body})
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, errors.New("opensearch: count response is nil")
	}
	return resp.Count, nil
}

// MatchAll 返回 match_all 查询体。
func MatchAll() map[string]interface{} {
	return map[string]interface{}{
		"query": map[string]interface{}{"match_all": map[string]interface{}{}},
	}
}

// ============================================================================
// 索引管理
// ============================================================================

// CreateIndex 创建索引 (body 可为 settings/mappings, 也可为 nil)。
func (m *openSearch) CreateIndex(tag, index string, body interface{}) (*opensearchapi.IndicesCreateResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	r, err := toReader(body)
	if err != nil {
		return nil, err
	}
	return cli.Indices.Create(context.Background(), opensearchapi.IndicesCreateReq{Index: index, Body: r})
}

// DeleteIndex 删除索引。
func (m *openSearch) DeleteIndex(tag string, indices ...string) (*opensearchapi.IndicesDeleteResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	ignore := true
	req := opensearchapi.IndicesDeleteReq{Indices: indices}
	req.Params.IgnoreUnavailable = &ignore
	return cli.Indices.Delete(context.Background(), req)
}

// IndexExists 判断索引是否存在。
func (m *openSearch) IndexExists(tag, index string) (bool, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return false, err
	}
	resp, err := cli.Indices.Exists(context.Background(), opensearchapi.IndicesExistsReq{Indices: []string{index}})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, errors.New("opensearch: index exists response is nil")
	}
	return resp != nil && resp.StatusCode == http.StatusOK, nil
}

// Refresh 刷新索引 (使写入立即可被检索)。
func (m *openSearch) Refresh(tag string, indices ...string) (*opensearchapi.IndicesRefreshResp, error) {
	cli, err := m.resolve(tag)
	if err != nil {
		return nil, err
	}
	return cli.Indices.Refresh(context.Background(), &opensearchapi.IndicesRefreshReq{Index: indices})
}

// ============================================================================
// 内部工具
// ============================================================================

// toReader 将任意对象转为 io.Reader (nil 返回 nil, io.Reader 直接透传, 其余 JSON 序列化)。
func toReader(v interface{}) (io.Reader, error) {
	if v == nil {
		return nil, nil
	}
	if r, ok := v.(io.Reader); ok {
		return r, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}
