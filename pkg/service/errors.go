package service

import "errors"

// 业务错误，由 API Handler 映射为 HTTP 状态码。
// 这些错误值是 API 对外契约的一部分：新增错误不得改变既有错误的含义。
var (
	ErrInvalidRequest    = errors.New("invalid request")
	ErrSignatureInvalid  = errors.New("signature invalid")
	ErrInsufficientFunds = errors.New("insufficient available margin")
	ErrOrderNotFound     = errors.New("order not found")
	ErrOrderNotOwned     = errors.New("order not owned by user")
	ErrMatchFailed       = errors.New("matcher failed")
	ErrAlreadySettled    = errors.New("order already settled")
	// ErrOrderIDConflict 同一订单 ID 已被不同参数或不同用户使用，明确拒绝覆盖。
	ErrOrderIDConflict = errors.New("order id already used with different parameters")
	// ErrTradingHalted 撮合持久化失败后订单簿进入安全隔离，暂停接受新订单/撤单撮合。
	ErrTradingHalted = errors.New("trading halted: orderbook unavailable until recovery")

	ErrFillNotFound  = errors.New("fill not found")
	ErrInvalidCursor = errors.New("invalid cursor")

	// ErrTIFNotAuthorized 客户端请求的执行策略不在订单签名可授权的范围内。
	// TIF 不属于 EIP-712 Order 字段，任何非默认策略都必须拒绝，而不是静默接受。
	ErrTIFNotAuthorized = errors.New("time in force not authorized by order signature")
	// ErrExecutionNotReady 订单已通过入口校验，但后续执行阶段（Risk/Margin/Matching）尚未就绪。
	// 返回该错误前必须已回滚本次 Claim，不得留下未撮合的空订单。
	ErrExecutionNotReady = errors.New("order execution stage not ready")
	// ErrOrderStateUnavailable Claim 冲突后订单行不可读，属于可重试的一致性问题。
	ErrOrderStateUnavailable = errors.New("order claim state unavailable")
	// ErrInvalidTransition 订单状态转换不合法（例如对 FILLED/CANCELLED 终态执行普通更新）。
	ErrInvalidTransition = errors.New("invalid order state transition")

	// ErrExecutionUncertain 执行可能已产生副作用，禁止盲目重试、释放资金或删除订单 Claim。
	ErrExecutionUncertain = errors.New("order execution outcome uncertain")
	// ErrDuplicateNonce 同一签名者的 nonce 已被其它订单占用（签名重放）。
	ErrDuplicateNonce = errors.New("nonce already used")
	// ErrCancelReleasePending 撤单业务事实已持久化，但剩余保证金释放尚未完成；可幂等重试释放。
	ErrCancelReleasePending = errors.New("order cancelled but margin release pending")
	// ErrOrderInProgress 表示另一个请求已成功 Claim，执行阶段尚未终结。
	ErrOrderInProgress = errors.New("order execution in progress")
	// ErrMatchNoSideEffects Matcher 已明确未改变订单簿、未持久化 Fill，可补偿 Reserve 并回滚 Claim。
	ErrMatchNoSideEffects = errors.New("matching failed without side effects")
)
