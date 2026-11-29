package uploader

import (
	"bytes"
	"errors"
	"io/ioutil"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/spf13/viper"

	"zendea/util"
	"zendea/util/log"
	"zendea/util/urls"
)

var (
	aliyun = NewAliyun()
	local  = NewLocal()
)

func PutImage(data []byte) (string, error) {
	if viper.GetString("uploader.enable") == "aliyun" {
		return aliyun.PutImage(data)
	} else {
		return local.PutImage(data)
	}
}

func PutObject(key string, data []byte) (string, error) {
	if viper.GetString("uploader.enable") == "aliyun" {
		return aliyun.PutObject(key, data)
	} else {
		return local.PutObject(key, data)
	}
}

func CopyImage(originUrl string) (string, error) {
	if viper.GetString("uploader.enable") == "aliyun" {
		return aliyun.CopyImage(originUrl)
	} else {
		return local.CopyImage(originUrl)
	}
}

func NewAliyun() *aliyunOssUploader {
	return &aliyunOssUploader{
		once:   sync.Once{},
		bucket: nil,
	}
}

func NewLocal() *localUploader {
	return &localUploader{}
}

type uploader interface {
	PutImage(data []byte) (string, error)
	PutObject(key string, data []byte) (string, error)
	CopyImage(originUrl string) (string, error)
}

// 阿里云oss
type aliyunOssUploader struct {
	once   sync.Once
	bucket *oss.Bucket
}

func (aliyun *aliyunOssUploader) PutImage(data []byte) (string, error) {
	key := generateImageKey(data)
	return aliyun.PutObject(key, data)
}

func (aliyun *aliyunOssUploader) PutObject(key string, data []byte) (string, error) {
	bucket := aliyun.getBucket()
	if err := bucket.PutObject(key, bytes.NewReader(data)); err != nil {
		return "", err
	}

	return urls.UrlJoin(viper.GetString("uploader.oss.host"), key), nil
}

func (aliyun *aliyunOssUploader) CopyImage(originUrl string) (string, error) {
	data, err := download(originUrl)
	if err != nil {
		return "", err
	}
	return aliyun.PutImage(data)
}

func (aliyun *aliyunOssUploader) getBucket() *oss.Bucket {
	aliyun.once.Do(func() {
		if client, err := oss.New(viper.GetString("uploader.oss.endpoint"), viper.GetString("uploader.oss.access_id"), viper.GetString("uploader.oss.access_secret")); err != nil {
			log.Error(err.Error())
		} else if aliyun.bucket, err = client.Bucket(viper.GetString("uploader.oss.bucket")); err != nil {
			log.Error(err.Error())
		}
	})
	return aliyun.bucket
}

// 本地文件系统
type localUploader struct{}

func (local *localUploader) PutImage(data []byte) (string, error) {
	key := generateImageKey(data)
	return local.PutObject(key, data)
}

func (local *localUploader) PutObject(key string, data []byte) (string, error) {
	if err := os.MkdirAll("/", os.ModeDir); err != nil {
		return "", err
	}

	filename := filepath.Join(viper.GetString("uploader.local.path"), key)
	if err := os.MkdirAll(filepath.Dir(filename), os.ModePerm); err != nil {
		return "", err
	}
	if err := ioutil.WriteFile(filename, data, os.ModePerm); err != nil {
		return "", err
	}
	return urls.UrlJoin(viper.GetString("uploader.local.host"), key), nil
}

func (local *localUploader) CopyImage(originUrl string) (string, error) {
	data, err := download(originUrl)
	if err != nil {
		return "", err
	}
	return local.PutImage(data)
}

// generateKey 生成图片Key
func generateImageKey(data []byte) string {
	md5 := util.MD5Bytes(data)
	return filepath.Join("images", util.TimeFormat(time.Now(), "2006/01/02/"), md5+".jpg")
}

// blockedCIDRs lists address ranges that must never be reachable through
// server-side fetches to prevent SSRF against internal and cloud-metadata
// services.
var blockedCIDRs = func() []*net.IPNet {
	ranges := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16",
		"198.18.0.0/15",
		"::1/128", "::/128", "fc00::/7", "fe80::/10",
	}
	nets := make([]*net.IPNet, 0, len(ranges))
	for _, r := range ranges {
		if _, n, err := net.ParseCIDR(r); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

func isBlockedIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, n := range blockedCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// safeHTTPClient refuses connections to non-public addresses. The Control hook
// runs after DNS resolution on the actual dialed address, so it also defeats
// DNS rebinding and blocks redirects to internal targets.
var safeHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(network, address string, c syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip := net.ParseIP(host)
				if ip == nil || isBlockedIP(ip) {
					return errors.New("request to non-public address is not allowed")
				}
				return nil
			},
		}).DialContext,
	},
}

func download(rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("unsupported url scheme")
	}
	rsp, err := safeHTTPClient.Get(rawURL)
	if err != nil {
		return nil, err
	}
	defer rsp.Body.Close()
	return ioutil.ReadAll(rsp.Body)
}
