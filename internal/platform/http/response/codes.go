package response

const (
	CodeOK              = 0
	CodeBadRequest      = 400
	CodeUnauthorized    = 401
	CodeForbidden       = 403
	CodeNotFound        = 404
	CodeConflict        = 409
	CodeTooManyRequests = 429
	CodeInternal        = 500
	// CodeServiceUnavailable 上游 / 依赖暂不可用（账号核验不可用等 fail-closed 拒绝）。
	CodeServiceUnavailable = 503
)
