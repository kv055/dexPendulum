# `internal/wallethub/lnd_lightning.go`

Source package: `lnd`

Node, peer and channel calls of the LND client. Most results are LND's own
messages (`lnrpc`), exported under local names such as `Channel`.

- `OpenChannel` refuses negative fees and targets, because LND's fields are
  unsigned.
- `CloseChannel` takes a channel point (`txid:index`) and returns as soon as LND
  has broadcast the closing transaction. It does not wait for confirmation.

See [lnd_client.md](lnd_client.md) for the connection and error rules.
