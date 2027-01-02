# Rules for purchase, hedge and transfer

Every trade that buys BTC on an exchange goes through the same three steps: buy
the BTC, hedge it, send it out. These rules are the same for every DEX and for
Binance, Kraken and Coinbase. `internal/tradeflow/exchange_steps.go` is the only
code that applies them, and `TestExchangeRules` checks them for every combination.
[Trades without a hedge](#trades-without-a-hedge) use the same code to buy and send.
[Trades that the DEX ends early](#when-the-dex-ends-a-trade-early) have one rule as
well.

## Principles

1. **Write it down first.** Every order and transfer gets its own ID. The ID is
   saved before anything is sent.
2. **Only proof counts.** "Nothing happened" needs proof: the exchange refused,
   it closed the order empty, or nothing was sent. No reply, "not found" or a
   missing amount means the result is unknown.
3. **A clear no may be tried again.** Three attempts in total, each with a new ID.
4. **An unknown result is never sent again.** You get an alert and the program
   keeps looking up the first request for 30 minutes.
5. **"Your turn" is final.** Once a trade stops for review, the program sends
   nothing more for it.

## What happens in each case

| Case | Buy | Hedge | Transfer |
| --- | --- | --- | --- |
| Everything worked | Hedge it | Send the BTC | Wait for arrival |
| Only part worked | Hedge what was bought, rounded down to the exchange's step. Then stop | Save the size that is really open. No second order. Stop | Not possible. If less arrives than needed, stop before paying the DEX |
| Nothing happened, or refused | The trade ends. Nothing is owed | Try again, three attempts in total. Then stop: the BTC is unhedged | Try again, three attempts in total. Then stop: the BTC is hedged and still on the exchange |
| Exchange unreachable before sending | The trade ends | Keep trying for 30 minutes, then stop | Keep trying for 30 minutes, then stop |
| Result unknown, or no reply | Never buy again. Alert, look it up for 30 minutes, then stop | Never hedge again. Alert, look it up for 30 minutes, then stop | Never send again. Alert, look it up for 30 minutes, then stop |
| Program restarted | Look up the saved ID | No ID saved: hedge now. ID saved: look it up | No ID saved: send now. ID saved: look it up |

As soon as an unknown result becomes known, the trade follows the row for that
result.

## Limits

- BTC leaves the exchange only within one hour of the purchase, or until the Bisq
  deadline if that is earlier. After that the trade stops with the BTC hedged on
  the exchange.
- A hedge has no such limit, because it only protects BTC that was bought.
- A hedge opens only while the futures account has no other BTC position.
- BTC leaves the exchange only after the full hedge is saved.

## Trades without a hedge

These trades pay the DEX from our own wallet. Afterwards the program buys the same
amount on the exchange and sends it to our wallet. Only two things are different:
when it buys, and that it must buy everything, because the BTC is already gone.
`TestRefillRules` checks this part.

**When it buys.** Once the offer is taken and the DEX has our BTC, never earlier. How
a trade gets there depends on the DEX:

- **Bisq:** send BTC to the Bisq wallet, take the offer, wait for the first
  confirmation of the deposit.
- **HodlHodl, Peach:** take the offer, send BTC to its deposit address.
- **RoboSats:** take the offer, lock BTC over Lightning.

| Case | Buy | Send to our wallet |
| --- | --- | --- |
| Everything worked | Send it | Wait for arrival |
| Only part worked | Buy what is missing | Not possible |
| Nothing happened, or refused | Try again | Try again, three attempts in total. Then stop: the BTC is still on the exchange |
| Exchange unreachable before sending | Try again | Keep trying for 30 minutes, then stop |
| Result unknown, or no reply | Never buy it again. Alert, look it up for 30 minutes, then stop | Never send again. Alert, look it up for 30 minutes, then stop |
| Program restarted | No ID saved: buy now. ID saved: look it up | No ID saved: send now. ID saved: look it up |

- **How long it tries to buy:** one hour from the first purchase that did not buy
  everything, within the price limit of the whole trade. Then it stops. If the missing
  part is below the exchange's smallest order, it stops at once.
- **The DEX ended the trade before everything was bought:** it buys nothing more and
  stops. It asks the DEX before every purchase, except in the first three minutes after
  the DEX had the BTC. Without an answer it does not buy and tries again.
- **The DEX ended the trade after everything was bought:** it still sends the BTC to
  our wallet. Once the DEX returns its BTC, you have that much too much.
- The transfer has no time limit, because it goes to our own wallet.
- "Stop" ends only this purchase. The sale on the DEX goes on. New trades stay blocked
  until our wallet is full again.

## When the DEX ends a trade early

The sale price is fixed once the DEX holds the BTC, so the hedge is closed then. The
DEX can still report that the trade was cancelled, expired, failed or is in dispute.
`internal/healthcheck/ended_sale.go` applies this rule for every DEX. `TestEndedSale`
checks it, and `TestReturnedBTC` checks the new hedge.

| Case | What happens |
| --- | --- |
| Hedge still open | It stays open. Once the BTC is back, sell it and close the hedge together |
| Hedge closed, BTC is back | One new hedge of the same size, with the hedge rules above. Then sell the BTC and close the hedge together |
| Hedge closed, BTC is not back, or only part of it | No new hedge. The program keeps checking whether the BTC is back |
| The buyer's payment has arrived | No new hedge. Settle the trade on the DEX |

A trade without a hedge has nothing to hedge again. Once the BTC is back and the
program is done with its own purchase, the trade stops for you to close it.

You get one alert for each case. "BTC is back" needs proof, and only this proof
differs between DEXes:

- **Bisq:** a confirmed payout from the trade's deposit to our payout address, which
  the Bisq wallet shows as confirmed.
- **HodlHodl, Peach:** a confirmed transaction in our wallet that spends the trade's
  deposit. It may be up to 10,000 sats smaller than the hedge, for the mining fee.
- **RoboSats, Mostro:** our Lightning node reports that the locked payment failed.
- **Bisq 2:** the BTC never left our wallet, because no payment to the buyer was
  started.

## What may differ

- **DEX:** where the BTC is sent (our wallet, or the Bisq wallet) and everything
  after it arrives. Each DEX has its own way to take an offer and pay, and its own
  proof that BTC came back.
- **Exchange:** only how to ask it. Kraken cannot look up a hedge order that
  closed more than a few seconds ago, or a transfer by our ID. The rule stays the
  same, so an unknown result on Kraken more often ends in a review.

## What counts as proof of a refusal

Everything not listed here is an unknown result.

- **Binance:** an HTTP 4xx reply with an error code, except 408, 409 and the codes
  `-1000`, `-1001`, `-1006`, `-1007` and duplicate IDs.
- **Kraken futures:** a `sendStatus` that Kraken documents as "not placed", or an
  authentication, nonce or rate limit error.
- **Kraken spot and transfers:** `EAPI`, `EOrder`, `EFunding`, `EAccount` and
  `ETrade` errors, and `EGeneral` for permissions or arguments.
- **Coinbase:** `success: false`, or an HTTP 4xx reply except 408 and 409, unless
  the reason is a duplicate ID or unknown.
