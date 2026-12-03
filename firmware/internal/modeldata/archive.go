package modeldata

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"strings"
)

const (
	maxCompressedArchive = 16 << 20
	maxExpandedArchive   = 64 << 20
	maxDataFile          = 8 << 20
)

// LoadArchive 读取 GitHub 按提交生成的 tar.gz。只在内存中解码服务商与产品 JSON，
// 文件名和归档元数据用于核对提交，仓库内的其他内容不参与合成。
func LoadArchive(r io.Reader, tag Tag, commit string) (Input, error) {
	if parsed, ok := ParseTag(tag.Name); !ok || parsed != tag {
		return Input{}, errors.New("模型数据版本不是正式发布标签")
	}
	if !commitRE.MatchString(commit) {
		return Input{}, errors.New("模型数据提交 SHA 无效")
	}
	compressed := &io.LimitedReader{R: r, N: maxCompressedArchive + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return Input{}, errors.New("模型数据归档的 gzip 格式无效")
	}
	defer gz.Close()
	expanded := &io.LimitedReader{R: gz, N: maxExpandedArchive + 1}
	in := Input{Tag: tag, Commit: commit, Providers: map[string]Provider{}}
	err = in.readTar(tar.NewReader(expanded))
	if err == nil {
		// tar 可以提前读到结束块；继续读取零填充直到 gzip 校验尾和响应末尾。
		err = readTarPadding(expanded)
	}
	if compressed.N == 0 || expanded.N == 0 {
		return Input{}, errors.New("模型数据归档超过大小上限")
	}
	if err != nil {
		return Input{}, err
	}
	return in.complete()
}

func (in *Input) readTar(tr *tar.Reader) error {
	root := "llm-model-data-" + in.Commit
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("模型数据归档的 tar 格式无效或不完整")
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if sha := hdr.PAXRecords["comment"]; sha != "" && sha != in.Commit {
				return errors.New("模型数据归档的提交与标签不符")
			}
			continue
		}
		name := hdr.Name
		if hdr.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
			if name == root {
				continue
			}
		}
		rel, ok := strings.CutPrefix(name, root+"/")
		if !ok || !fs.ValidPath(rel) || rel == "." || strings.Contains(rel, `\`) {
			return errors.New("模型数据归档的路径与提交目录不符")
		}
		provider, offering := dataFileIDs(rel)
		if provider == "" {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size > maxDataFile {
			return errors.New("归档中的模型数据文件类型或大小无效")
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return errors.New("读取归档中的模型数据文件失败")
		}
		if err := in.addFile(provider, offering, raw); err != nil {
			return err
		}
	}
}

func readTarPadding(r io.Reader) error {
	var buf [4096]byte
	for {
		n, err := r.Read(buf[:])
		if len(bytes.Trim(buf[:n], "\x00")) != 0 {
			return errors.New("模型数据归档的末尾填充无效")
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("模型数据归档的 gzip 校验失败")
		}
	}
}
