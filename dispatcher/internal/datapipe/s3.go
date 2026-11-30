// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package datapipe

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// uploadImages fetches each output image from the ComfyUI pod and uploads to S3.
// Images are buffered in memory to provide Content-Length (required by S3).
// Returns the list of S3 keys for inclusion in the Bento event.
func (p *Pipeline) uploadImages(ctx context.Context, rec CompletionRecord) []string {
	now := time.Now().UTC()
	datePath := fmt.Sprintf("%d/%02d/%02d", now.Year(), now.Month(), now.Day())

	var keys []string
	for _, filename := range rec.OutputFilenames {
		key := fmt.Sprintf("comfyui/%s/%s/%s/%s", rec.Workflow, datePath, rec.PromptID, filename)

		body, contentType, err := rec.FetchImage(ctx, filename)
		if err != nil {
			p.logger.Error("datapipe: failed to fetch image from pod",
				"prompt_id", rec.PromptID,
				"filename", filename,
				"error", err,
			)
			continue
		}

		// Buffer the image body — S3 PutObject requires Content-Length,
		// and the HTTP response body is a stream with unknown size.
		imgData, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			p.logger.Error("datapipe: failed to read image body",
				"prompt_id", rec.PromptID,
				"filename", filename,
				"error", err,
			)
			continue
		}

		contentLength := int64(len(imgData))
		_, err = p.s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        &p.cfg.ImagesBucket,
			Key:           &key,
			Body:          bytes.NewReader(imgData),
			ContentType:   &contentType,
			ContentLength: &contentLength,
		})

		if err != nil {
			p.logger.Error("datapipe: failed to upload image to S3",
				"prompt_id", rec.PromptID,
				"bucket", p.cfg.ImagesBucket,
				"key", key,
				"error", err,
			)
			continue
		}

		p.logger.Info("datapipe: image uploaded to S3",
			"prompt_id", rec.PromptID,
			"key", key,
			"size_bytes", contentLength,
		)
		keys = append(keys, key)
	}
	return keys
}

// S3KeyPrefix returns the expected S3 key prefix for a given workflow and prompt.
// Exported for test validation.
func S3KeyPrefix(workflow, promptID string) string {
	now := time.Now().UTC()
	return fmt.Sprintf("comfyui/%s/%d/%02d/%02d/%s/",
		workflow, now.Year(), now.Month(), now.Day(), promptID)
}
