// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package shuttle

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// Image is a picture a tool returns for the model to see (a screenshot, a
// chart, a scanned page). Data is standard base64 without a data: prefix.
//
// Images ride on Result.Images, never in Result.Data: the agent sends them
// to the provider as image content next to the tool result's text, so the
// model looks at the picture instead of reading its base64 as text. They are
// not persisted (Result.Images is not marshaled), like the images on a user
// turn: a session read back from storage has the result's text only.
type Image struct {
	// MediaType is one of image/png, image/jpeg, image/gif, image/webp.
	MediaType string
	// Data is the image bytes in standard base64.
	Data string
}

// MaxImageBytes is the largest decoded image a tool result may carry. It is
// the smallest per-image limit of the providers that accept images in tool
// results (Anthropic: 5 MB).
const MaxImageBytes = 5 * 1024 * 1024

// MaxImagesPerResult caps the images one tool result carries; more are
// dropped with a note in the result's text (see ImagesNote).
const MaxImagesPerResult = 8

// imageMediaTypes are the media types every image-capable provider accepts.
var imageMediaTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// CheckImage reports why an image cannot be sent to a model, or nil.
func CheckImage(img Image) error {
	mt := strings.ToLower(strings.TrimSpace(img.MediaType))
	if !imageMediaTypes[mt] {
		return fmt.Errorf("image media type %q is not one of image/png, image/jpeg, image/gif, image/webp", img.MediaType)
	}
	if img.Data == "" {
		return fmt.Errorf("image has no data")
	}
	if base64.StdEncoding.DecodedLen(len(img.Data)) > MaxImageBytes+2 {
		return fmt.Errorf("image is larger than %d bytes", MaxImageBytes)
	}
	n, err := base64.StdEncoding.Decode(make([]byte, base64.StdEncoding.DecodedLen(len(img.Data))), []byte(img.Data))
	if err != nil {
		return fmt.Errorf("image data is not standard base64: %w", err)
	}
	if n > MaxImageBytes {
		return fmt.Errorf("image is larger than %d bytes", MaxImageBytes)
	}
	return nil
}

// UsableImages returns the images that pass CheckImage, at most
// MaxImagesPerResult of them with their media type normalized, and one line
// per image left out saying why ("" when none was).
func UsableImages(images []Image) (kept []Image, note string) {
	var dropped []string
	for i, img := range images {
		if err := CheckImage(img); err != nil {
			dropped = append(dropped, fmt.Sprintf("image %d not shown: %v", i+1, err))
			continue
		}
		if len(kept) == MaxImagesPerResult {
			dropped = append(dropped, fmt.Sprintf("image %d not shown: a tool result carries at most %d images", i+1, MaxImagesPerResult))
			continue
		}
		img.MediaType = strings.ToLower(strings.TrimSpace(img.MediaType))
		kept = append(kept, img)
	}
	return kept, strings.Join(dropped, "\n")
}
