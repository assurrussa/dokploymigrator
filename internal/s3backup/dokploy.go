package s3backup

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

// Locate verifies exactly one v0.32 object from the last successful run.
// Fuzzy names and unsigned manifest hints never authorize a restore.
func (c *Client) Locate(ctx context.Context, app string, b model.Backup) (*model.BackupCandidate, error) {
	prefix := strings.Trim(strings.TrimSpace(b.Prefix), "/")
	if prefix != "" {
		prefix += "/"
	}
	if b.Kind == "web-server" {
		app = b.BackupName
	}
	if b.ServiceName != "" {
		app += "_" + b.ServiceName
	}
	prefix += app + "/"
	if app == "" || strings.Contains(app, "/") || strings.Contains(prefix, "../") || !strings.HasPrefix(prefix, c.prefix) {
		return nil, errors.New("invalid backup prefix")
	}
	pages := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{Bucket: aws.String(c.bucket), Prefix: aws.String(prefix)})
	var candidate *model.BackupCandidate
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, errors.New("cannot list backup objects")
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			if !strings.HasPrefix(key, prefix) || !matchesRun(strings.TrimPrefix(key, prefix), b) {
				continue
			}
			if candidate != nil {
				return nil, errors.New("ambiguous backup objects")
			}
			candidate = &model.BackupCandidate{
				Key: key, ETag: aws.ToString(obj.ETag), Size: aws.ToInt64(obj.Size),
				LastModified: aws.ToTime(obj.LastModified), Confidence: "schedule",
			}
		}
	}
	if candidate == nil {
		return nil, ErrMissingObject
	}
	if candidate.Size <= 0 || candidate.ETag == "" {
		return nil, errors.New("incomplete S3 metadata")
	}
	head, err := c.s3.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.bucket), Key: &candidate.Key, IfMatch: &candidate.ETag,
	})
	if err != nil || aws.ToInt64(head.ContentLength) != candidate.Size || aws.ToString(head.ETag) != candidate.ETag {
		return nil, errors.New("backup object changed or inaccessible")
	}
	return candidate, nil
}

// ErrMissingObject means listing completed but no exact match was found.
var ErrMissingObject = errors.New("backup object missing")

func matchesRun(file string, b model.Backup) bool {
	start, err := time.Parse(time.RFC3339Nano, b.Started)
	if err != nil {
		return false
	}
	end, err := time.Parse(time.RFC3339Nano, b.LastSuccess)
	if err != nil || end.Before(start) {
		return false
	}
	prefix, suffix := b.Volume+"-", ".tar"
	if b.Kind != "volume" {
		prefix = ""
		if b.CustomName != "" {
			prefix = b.CustomName + "-"
		}
		ext := ".sql.gz"
		if b.Kind == "mongo" {
			ext = ".bson.gz"
		}
		suffix = "-" + b.BackupName[strings.LastIndex(b.BackupName, "-")+1:] + ext
	}
	if b.Encrypted {
		suffix += ".bin"
	}
	if b.Kind == "web-server" {
		prefix = "webserver-backup-" + prefix
		suffix = ".zip"
		if b.Encrypted {
			suffix += ".bin"
		}
	}
	stamp := strings.TrimSuffix(strings.TrimPrefix(file, prefix), suffix)
	if file != prefix+stamp+suffix {
		return false
	}
	if len(stamp) != 24 || stamp[19] != '-' {
		return false
	}
	at, err := time.Parse("2006-01-02T15-04-05.000Z", stamp[:19]+"."+stamp[20:])
	return err == nil && !at.Before(start) && !at.After(end)
}

// OpenVerified binds the download to the reviewed object version.
func (c *Client) OpenVerified(ctx context.Context, obj model.BackupCandidate) (io.ReadCloser, error) {
	if obj.ETag == "" || obj.Size <= 0 || !strings.HasPrefix(obj.Key, c.prefix) {
		return nil, errors.New("unverified object")
	}
	out, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.bucket), Key: &obj.Key, IfMatch: &obj.ETag})
	if err != nil {
		return nil, errors.New("cannot download reviewed object")
	}
	if aws.ToInt64(out.ContentLength) != obj.Size || aws.ToString(out.ETag) != obj.ETag {
		_ = out.Body.Close()
		return nil, errors.New("reviewed object changed")
	}
	return out.Body, nil
}
