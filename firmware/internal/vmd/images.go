package vmd

// VM 镜像（docs/firmware/hosts.md#节点组件）：images/<版本>/ 下放 guest 内核 vmlinux、rootfs.ext4 与 image.json。两部分各是一个 gzip 制品，
// 按流解压到临时文件（稀疏写），同时核对压缩前后的长度与 SHA-256；内核要是 x86-64 的 ELF，rootfs 要有 ext4
// 超级块并含版本标记 lgvm1{<版本>|}lgvm1。在线安装一次下两部分；离线上传一次一部分，两部分都核对通过才算装好。
// 节点保留最近两个完整版本（正在被重建 / 新建拷贝的版本不删）；VM 的内核在建 VM 与重建时硬链接进 VM 目录，
// 删镜像不影响已有 VM。

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	imageKernelFile = "vmlinux"
	imageRootfsFile = "rootfs.ext4"
	imageMetaFile   = "image.json"
	// keepImages 是保留的完整镜像版本数。
	keepImages = 2
)

// imageMeta 是 images/<版本>/image.json。
type imageMeta struct {
	Artifact    ImageArtifact `json:"artifact"`
	Parts       []string      `json:"parts"`
	Complete    bool          `json:"complete"`
	InstalledAt string        `json:"installed_at,omitempty"`
}

func (m *imageMeta) has(part string) bool {
	for _, p := range m.Parts {
		if p == part {
			return true
		}
	}
	return false
}

func validateImagePart(p ImagePart, what string, maxGz, max int64, download bool) error {
	if p.GzSize <= 0 || p.GzSize > maxGz || p.Size <= 0 || p.Size > max || !validSHA(p.GzSHA256) || !validSHA(p.SHA256) {
		return newErr(CodeInvalid, what+"的长度或 SHA-256 不合法")
	}
	if download && !strings.HasPrefix(p.URL, "https://") {
		return newErr(CodeInvalid, what+"的下载地址须是 https")
	}
	return nil
}

func validateImageArtifact(a ImageArtifact, download bool) error {
	if !imageVersionRE.MatchString(a.Version) {
		return newErr(CodeInvalid, "镜像版本须形如 YYMMDDHHMM-xxxx")
	}
	if a.Arch != nodeArch {
		return newErr(CodeInvalid, "镜像架构须是 "+nodeArch)
	}
	if err := validateImagePart(a.Kernel, "内核", maxKernelGz, maxKernel, download); err != nil {
		return err
	}
	return validateImagePart(a.Rootfs, "rootfs", maxRootfsGz, maxRootfs, download)
}

// sameImageArtifact 比较两份清单的内容（地址不算：同一份制品可以换地方下）。
func sameImageArtifact(a, b ImageArtifact) bool {
	strip := func(p ImagePart) ImagePart { p.URL = ""; return p }
	return a.Version == b.Version && a.Arch == b.Arch && strip(a.Kernel) == strip(b.Kernel) && strip(a.Rootfs) == strip(b.Rootfs)
}

func readImageMeta(l layout, version string) *imageMeta {
	var m imageMeta
	if err := readJSON(filepath.Join(l.imageDir(version), imageMetaFile), &m); err != nil || m.Artifact.Version != version {
		return nil
	}
	return &m
}

func imageView(m *imageMeta) Image {
	im := Image{Version: m.Artifact.Version, Complete: m.Complete, InstalledAt: m.InstalledAt, Parts: append([]string(nil), m.Parts...)}
	if m.has(ImagePartKernel) {
		im.KernelBytes = m.Artifact.Kernel.Size
	}
	if m.has(ImagePartRootfs) {
		im.RootfsBytes = m.Artifact.Rootfs.Size
	}
	return im
}

// listImages 列出本地镜像，新版本在前。
func listImages(l layout) []Image {
	entries, _ := os.ReadDir(l.imagesDir())
	out := []Image{}
	for _, e := range entries {
		if !e.IsDir() || !imageVersionRE.MatchString(e.Name()) {
			continue
		}
		if m := readImageMeta(l, e.Name()); m != nil {
			out = append(out, imageView(m))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out
}

// latestImage 是最新的完整镜像版本（没有为空串）。
func latestImage(l layout) string {
	for _, im := range listImages(l) {
		if im.Complete {
			return im.Version
		}
	}
	return ""
}

// installImage 装一个镜像版本：part 为空时节点直连下载两部分，否则 body 是那一部分的 gzip 流。
func (s *Server) installImage(ctx context.Context, a ImageArtifact, part string, body io.Reader) (*Image, error) {
	download := body == nil
	if err := validateImageArtifact(a, download); err != nil {
		return nil, err
	}
	parts := []string{ImagePartKernel, ImagePartRootfs}
	if !download {
		if part != ImagePartKernel && part != ImagePartRootfs {
			return nil, newErr(CodeInvalid, "part 须是 kernel 或 rootfs")
		}
		parts = []string{part}
	}
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	l := s.layout()
	dir := l.imageDir(a.Version)
	meta := readImageMeta(l, a.Version)
	if meta != nil && !sameImageArtifact(meta.Artifact, a) {
		if meta.Complete {
			return nil, newErr(CodeInvalid, fmt.Sprintf("镜像版本 %s 已装好，内容与这份清单不同", a.Version))
		}
		// 半截的旧上传与新清单对不上：作废重来。
		if err := os.RemoveAll(dir); err != nil {
			return nil, sysErr("清掉半截镜像", err)
		}
		meta = nil
	}
	if meta == nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, sysErr("建镜像目录", err)
		}
		meta = &imageMeta{Artifact: a, Parts: []string{}}
		if err := writeJSON0600(filepath.Join(dir, imageMetaFile), meta); err != nil {
			return nil, sysErr("写镜像清单", err)
		}
	}
	for _, p := range parts {
		if meta.has(p) {
			if body != nil {
				io.Copy(io.Discard, body)
			}
			continue
		}
		start := s.sys.Now()
		tmp, err := s.fetchImagePart(ctx, l, a, p, body)
		if err != nil {
			return nil, err
		}
		name, mode := imageKernelFile, os.FileMode(0o644)
		if p == ImagePartRootfs {
			name, mode = imageRootfsFile, 0o600
		}
		if err := os.Chmod(tmp, mode); err != nil {
			os.Remove(tmp)
			return nil, sysErr("设置权限", err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			os.Remove(tmp)
			return nil, sysErr("镜像入库", err)
		}
		meta.Parts = append(meta.Parts, p)
		if err := writeJSON0600(filepath.Join(dir, imageMetaFile), meta); err != nil {
			return nil, sysErr("写镜像清单", err)
		}
		s.log.Info("镜像部分已入库", "version", a.Version, "part", p, "bytes", partOf(a, p).Size, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	}
	if !meta.Complete && meta.has(ImagePartKernel) && meta.has(ImagePartRootfs) {
		meta.Complete = true
		meta.InstalledAt = s.now()
		if err := writeJSON0600(filepath.Join(dir, imageMetaFile), meta); err != nil {
			return nil, sysErr("写镜像清单", err)
		}
		s.pruneImages(l)
	}
	im := imageView(meta)
	return &im, nil
}

func partOf(a ImageArtifact, part string) ImagePart {
	if part == ImagePartRootfs {
		return a.Rootfs
	}
	return a.Kernel
}

// fetchImagePart 把一部分的 gzip 流解压进临时文件并核对：压缩前后的长度与摘要、形状。回临时文件路径。
func (s *Server) fetchImagePart(ctx context.Context, l layout, a ImageArtifact, part string, body io.Reader) (string, error) {
	p := partOf(a, part)
	what := map[string]string{ImagePartKernel: "内核", ImagePartRootfs: "rootfs"}[part]
	src, done, err := s.openSource(ctx, p.URL, body)
	if err != nil {
		return "", err
	}
	defer done()
	tmp, err := tmpFile(l, "image-"+part+"-*")
	if err != nil {
		return "", sysErr("建临时文件", err)
	}
	fail := func(err error) (string, error) {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	gz := newDigest()
	tee := io.TeeReader(io.LimitReader(src, p.GzSize+1), gz)
	raw := newDigest()
	marker := newMarkerScanner(imageMarker(a.Version))
	var copyErr error
	zr, err := gzip.NewReader(tee)
	if err != nil {
		copyErr = err
	} else {
		sw := &sparseWriter{f: tmp}
		sinks := []io.Writer{sw, raw}
		if part == ImagePartRootfs {
			sinks = append(sinks, marker)
		}
		_, copyErr = io.Copy(io.MultiWriter(sinks...), io.LimitReader(zr, p.Size+1))
		if copyErr == nil {
			copyErr = sw.finish()
		}
	}
	// 压缩流剩下的字节也要过摘要（解压提前停下时，比如超长）。
	if _, err := io.Copy(io.Discard, tee); err != nil && copyErr == nil {
		copyErr = err
	}
	if err := gz.check(what+"压缩包", p.GzSize, p.GzSHA256); err != nil {
		if body == nil && copyErr != nil && !errors.Is(copyErr, gzip.ErrHeader) && !errors.Is(copyErr, gzip.ErrChecksum) {
			// 下载没收全：是传输的问题（设备据此改走经设备中转），不是摘要的问题。
			return fail(s.readErr(true, what, copyErr))
		}
		return fail(err)
	}
	if copyErr != nil {
		return fail(newErr(CodeArtifactInvalid, what+"解压失败："+oneLine(copyErr.Error(), 120)))
	}
	if err := raw.check(what+"（解压后）", p.Size, p.SHA256); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", sysErr("写临时文件", err)
	}
	switch part {
	case ImagePartKernel:
		if err := checkELFx86(tmp.Name(), "内核"); err != nil {
			os.Remove(tmp.Name())
			return "", err
		}
	case ImagePartRootfs:
		if err := checkExt4(tmp.Name()); err != nil {
			os.Remove(tmp.Name())
			return "", err
		}
		if !marker.found {
			os.Remove(tmp.Name())
			return "", newErr(CodeArtifactInvalid, "rootfs 里没有版本标记 "+imageMarker(a.Version))
		}
	}
	return tmp.Name(), nil
}

// pruneImages 只留最近 keepImages 个完整版本（正被拷贝的版本不删）。调用方持 imgMu。
func (s *Server) pruneImages(l layout) {
	kept := 0
	for _, im := range listImages(l) {
		if !im.Complete {
			continue
		}
		kept++
		if kept <= keepImages || s.pinned(im.Version) {
			continue
		}
		if err := os.RemoveAll(l.imageDir(im.Version)); err == nil {
			s.log.Info("旧镜像已清理", "version", im.Version)
		}
	}
}

// deleteImage 删一个镜像版本：唯一的完整版本、正被拷贝的版本不删。
func (s *Server) deleteImage(version string) error {
	if !imageVersionRE.MatchString(version) {
		return newErr(CodeInvalid, "镜像版本须形如 YYMMDDHHMM-xxxx")
	}
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	l := s.layout()
	meta := readImageMeta(l, version)
	if meta == nil {
		if _, err := os.Stat(l.imageDir(version)); err != nil {
			return newErr(CodeNotFound, "节点上没有镜像版本 "+version)
		}
	}
	if meta != nil && meta.Complete {
		if s.pinned(version) {
			return newErr(CodeImageInUse, "有 VM 正在从镜像 "+version+" 建盘或重建，稍后再删")
		}
		complete := 0
		for _, im := range listImages(l) {
			if im.Complete {
				complete++
			}
		}
		if complete <= 1 {
			return newErr(CodeImageInUse, "镜像 "+version+" 是节点上唯一可用的版本，先装一个新版本再删")
		}
	}
	if err := os.RemoveAll(l.imageDir(version)); err != nil {
		return sysErr("删除镜像", err)
	}
	s.log.Info("镜像已删除", "version", version)
	return nil
}
