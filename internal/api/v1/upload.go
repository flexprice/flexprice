package v1

import (
	"fmt"
	"io"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
)

// readUploadedFile reads a multipart file field from a request whose body is capped at maxBodyBytes.
// missingHint tells the caller how to attach the file when the field is absent or malformed.
func readUploadedFile(c *gin.Context, field, missingHint string, maxBodyBytes int64) (data []byte, filename string, err error) {
	header, err := c.FormFile(field)
	if err != nil {
		if isRequestBodyTooLarge(err) {
			msg := fmt.Sprintf("Request body must be %d MiB or smaller", maxBodyBytes>>20)
			return nil, "", ierr.NewError(msg).WithHint(msg).Mark(ierr.ErrValidation)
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
