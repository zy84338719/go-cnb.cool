package cnb

import (
	"bytes"
	"container/list"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// defaultETagCacheMaxBody 是单条 ETag 缓存允许保存的最大响应体 (1MiB).
// 超过该体积的响应只做条件请求, 不缓存 body, 避免内存放大.
const defaultETagCacheMaxBody = 1 << 20

// etagKey 区分缓存条目: 同一个 URL 在不同凭据/内容协商下可能返回不同表示.
type etagKey struct {
	method string
	url    string
	auth   string
	accept string
}

// etagEntry 是不可变缓存条目. 淘汰/更新时替换指针而不是原地修改,
// 这样并发重试/重放持有旧指针时不会读到被改写的数据.
type etagEntry struct {
	key          etagKey
	etag         string
	body         []byte
	header       http.Header
	uncompressed bool
}

// etagCache 是按条目数限容的 LRU 缓存 (body 单条上限见 defaultETagCacheMaxBody).
type etagCache struct {
	mu      sync.Mutex
	max     int
	entries map[etagKey]*list.Element
	lru     *list.List
}

func newETagCache(maxEntries int) *etagCache {
	if maxEntries <= 0 {
		return nil
	}
	return &etagCache{
		max:     maxEntries,
		entries: make(map[etagKey]*list.Element, maxEntries),
		lru:     list.New(),
	}
}

func etagKeyFor(req *http.Request) etagKey {
	url := ""
	if req.URL != nil {
		url = req.URL.String()
	}
	return etagKey{
		method: req.Method,
		url:    url,
		auth:   req.Header.Get("Authorization"),
		accept: req.Header.Get("Accept"),
	}
}

// get 返回条目并提升为最近使用; 未命中返回 nil.
func (c *etagCache) get(key etagKey) *etagEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.entries[key]
	if elem == nil {
		return nil
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(*etagEntry)
}

// put 写入/替换条目并淘汰最久未使用的条目. 超过单条体积上限时跳过.
func (c *etagCache) put(key etagKey, resp *http.Response, body []byte) {
	if c == nil || resp == nil || len(body) > defaultETagCacheMaxBody {
		return
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return
	}
	entry := &etagEntry{
		key:          key,
		etag:         etag,
		body:         append([]byte(nil), body...),
		header:       resp.Header.Clone(),
		uncompressed: resp.Uncompressed,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem := c.entries[key]; elem != nil {
		elem.Value = entry // 替换而非改写, 旧指针仍可安全读取
		c.lru.MoveToFront(elem)
		return
	}
	elem := c.lru.PushFront(entry)
	c.entries[key] = elem
	for len(c.entries) > c.max {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.lru.Remove(back)
		delete(c.entries, back.Value.(*etagEntry).key)
	}
}

// updateETag 用新 ETag 替换条目 (304 响应可能刷新校验码), body 保持不变.
func (c *etagCache) updateETag(key etagKey, etag string) {
	if c == nil || etag == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.entries[key]
	if elem == nil {
		return
	}
	e := elem.Value.(*etagEntry)
	if e.etag == etag {
		return
	}
	elem.Value = &etagEntry{
		key:          e.key,
		etag:         etag,
		body:         e.body,
		header:       e.header,
		uncompressed: e.uncompressed,
	}
	c.lru.MoveToFront(elem)
}

// remove 删除条目 (服务端返回 no-store / 不再提供 ETag 时).
func (c *etagCache) remove(key etagKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem := c.entries[key]; elem != nil {
		c.lru.Remove(elem)
		delete(c.entries, key)
	}
}

// cacheableResponse 判断响应是否适合进入条件缓存:
// 仅 200 + ETag; 带 Vary/Set-Cookie/no-store/Content-Encoding 的响应
// 语义复杂或涉及隐私, 一律不缓存.
func cacheableResponse(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusOK {
		return false
	}
	if resp.Header.Get("ETag") == "" {
		return false
	}
	if resp.Header.Get("Vary") != "" {
		return false
	}
	if len(resp.Header.Values("Set-Cookie")) > 0 {
		return false
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return false
	}
	return !cacheControlNoStore(resp.Header.Get("Cache-Control"))
}

// replayCachedResponse 把 304 响应改写为 200 形响应: 状态码/状态文本/body
// 取缓存内容, 304 未携带的响应头用缓存头补齐.
func replayCachedResponse(resp *http.Response, e *etagEntry) {
	if resp.Header == nil {
		resp.Header = make(http.Header)
	}
	resp.StatusCode = http.StatusOK
	resp.Status = "200 OK"
	resp.Body = io.NopCloser(bytes.NewReader(e.body))
	for k, vv := range e.header {
		if len(resp.Header.Values(k)) == 0 {
			resp.Header[k] = append([]string(nil), vv...)
		}
	}
	resp.ContentLength = int64(len(e.body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(e.body)))
	resp.Uncompressed = e.uncompressed
}

func cacheControlNoStore(cc string) bool {
	for _, dir := range strings.Split(cc, ",") {
		if strings.EqualFold(strings.TrimSpace(dir), "no-store") {
			return true
		}
	}
	return false
}
