package binance

import (
	"commons/cexclient"
	sharedbinance "commons/cexclient/binance"
	"dexTakerController/internal/exchangeconnectors/cex"
)

// markRefusal marks err when Binance proves that it did not carry out an order or
// withdrawal. Its general and timeout codes leave the result open.
func markRefusal(err error) error {
	reply, ok := cexclient.AsError(err)
	if !ok {
		reply, ok = cexclient.AsError(sharedbinance.WrapError("", true, err))
	}
	if !ok || !cex.RefusedStatus(reply.HTTPStatus) {
		return err
	}
	switch reply.Code {
	case "", "-1000", "-1001", "-1006", "-1007", "-4115", "-4116":
		return err
	}
	return cex.Refused(err)
}
