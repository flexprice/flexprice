package v1

import (
	"io"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
)

// brandingTooLargeHint matches the image limit, not the larger body cap that trips first for big files.
const brandingTooLargeHint = "Image must be 512 KB or smaller"

// readUploadedFile reads a multipart file field from a request whose body is capped upstream.
// missingHint tells the caller how to attach the file; tooLargeHint is shown when the cap is hit.
func readUploadedFile(c *gin.Context, field, missingHint, tooLargeHint string) (data []byte, filename string, err error) {
	header, err := c.FormFile(field)
	if err != nil {
		if isRequestBodyTooLarge(err) {
			return nil, "", ierr.WithError(err).WithHint(tooLargeHint).Mark(ierr.ErrValidation)
		}
		return nil, "", ierr.WithError(err).WithHint(missingHint).Mark(ierr.ErrValidation)
	}

	file, err := header.Open()
	if err != nil {
		return nil, "", ierr.WithError(err).WithHint("Could not read the uploaded file").Mark(ierr.ErrValidation)
	}
	defer file.Close()

	data, err = io.ReadAll(file)
	if err != nil {
		return nil, "", ierr.WithError(err).WithHint("Could not read the uploaded file").Mark(ierr.ErrValidation)
	}
	return data, header.Filename, nil
}
