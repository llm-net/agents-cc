package modeldata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/catalogcheck"
	"github.com/llm-net/llm-gate/firmware/internal/egress"
	"github.com/llm-net/llm-gate/firmware/internal/platformcatalog"
)

const (
	repositorySlug = "llm-net/llm-model-data"
	archiveURL     = "https://codeload.github.com/" + repositorySlug + "/tar.gz/"
)

// 冒烟构建用 -ldflags -X 将标签查询指向回环地址。
var tagsAPIURL = "https://api.github.com/repos/" + repositorySlug + "/tags"

var ErrNotModified = errors.New("模型数据仓库的正式版本未变化")

// CatalogFile 是从一个固定提交合成并校验过的设备目录。
type CatalogFile struct {
	URL string
	Raw []byte
	Doc platformcatalog.Doc
}

// Client 匿名读取公开数据。API 与归档都沿用设备给数据升级选择的出站策略。
type Client struct {
	http *http.Client
}

func NewClient(router egress.Router) *Client {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{http: &http.Client{
		Transport:     egress.TransportFor(router, egress.ScopeOfficialSite, transport),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (*Client) ModelCatalogURL() string { return DefaultRepository }

// FetchModelCatalog 按远端正式标签选择版本，只用完整提交 SHA 下载。previous 是设备
// 已经校验的 tag@commit，仅在本地比较；仓库不会收到设备的版本或其他状态。
func (c *Client) FetchModelCatalog(ctx context.Context, previous string) (*CatalogFile, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	tag, commit, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tag.Version(); err != nil {
		return nil, errors.New("最新正式标签超出设备支持的版本范围")
	}
	if previous == tag.Name+"@"+commit {
		return nil, ErrNotModified
	}

	resp, err := c.get(ctx, archiveURL+commit, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	input, err := LoadArchive(resp.Body, tag, commit)
	if err != nil {
		return nil, fmt.Errorf("无法读取 %s 的模型数据快照", tag.Name)
	}
	output, err := Build(input, Options{})
	if err != nil {
		return nil, fmt.Errorf("%s 的数据无法合成为当前固件支持的模型目录", tag.Name)
	}
	if !catalogcheck.Check(output.Raw).OK() {
		return nil, fmt.Errorf("%s 合成的模型目录未通过校验", tag.Name)
	}
	return &CatalogFile{URL: DefaultRepository, Raw: output.Raw, Doc: output.Doc}, nil
}

// GitHub 的 tags API 提供解引用的提交 SHA，分页顺序不能用于判定最新版本。
func (c *Client) latest(ctx context.Context) (Tag, string, error) {
	var latest Tag
	var commit string
	for page := 1; ; page++ {
		tags, more, err := c.tagPage(ctx, page)
		if err != nil {
			return Tag{}, "", err
		}
		for _, entry := range tags {
			tag, ok := ParseTag(entry.Name)
			if !ok {
				continue
			}
			if tag == latest && entry.Commit.SHA != commit {
				return Tag{}, "", errors.New("标签查询期间正式版本的提交发生变化")
			}
			if latest.Less(tag) {
				latest, commit = tag, entry.Commit.SHA
			}
		}
		if !more {
			break
		}
	}
	if latest.Name == "" {
		return Tag{}, "", errors.New("模型数据仓库没有正式发布的标签")
	}
	if !commitRE.MatchString(commit) {
		return Tag{}, "", errors.New("模型数据仓库的正式标签缺少有效的提交 SHA")
	}
	return latest, commit, nil
}

type githubTag struct {
	Name   string `json:"name"`
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

func (c *Client) tagPage(ctx context.Context, page int) ([]githubTag, bool, error) {
	url := fmt.Sprintf("%s?per_page=100&page=%d", tagsAPIURL, page)
	resp, err := c.get(ctx, url, "application/vnd.github+json")
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return nil, false, errors.New("无法读取模型数据仓库的标签列表或单页超过大小上限")
	}
	var tags []githubTag
	if err := json.Unmarshal(raw, &tags); err != nil || tags == nil {
		return nil, false, errors.New("模型数据仓库的标签列表格式无效")
	}
	// 只从 Link 判断是否还有下一页，所有请求的目的地址都由本机生成。
	return tags, strings.Contains(resp.Header.Get("Link"), `rel="next"`), nil
}

func (c *Client) get(ctx context.Context, url, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.New("无法构造模型数据仓库请求")
	}
	req.Header.Set("Accept", accept)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("无法连接 GitHub 模型数据仓库")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub 模型数据仓库返回 HTTP %d", resp.StatusCode)
	}
	return resp, nil
}
