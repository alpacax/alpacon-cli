package utils

// WebFTPMessage gives the same guidance for workspace errors and asynchronous failures.
func WebFTPMessage(code string) string {
	switch code {
	case WebFTPFileTooLarge:
		return "This file exceeds the transfer size limit."
	case "webftp_invalid_metadata":
		return "The file name, byte count, or SHA-256 metadata is invalid."
	case "webftp_not_ready":
		return "The file is still being prepared. Check its status again."
	case "webftp_checksum_mismatch":
		return "File integrity verification failed. Start a new transfer."
	case "webftp_file_not_found":
		return "This file has expired or is no longer available. Request it again."
	case "webftp_transfer_not_found":
		return "Transfer not found."
	case "webftp_transfer_conflict":
		return "This report conflicts with the recorded transfer. Check its status."
	case WebFTPMultipartIncomplete:
		return "Some parts of this file are missing. Upload the missing parts and try again."
	case WebFTPStorageUnavailable:
		return "Storage is temporarily unavailable. Retry this operation."
	}
	return ""
}
