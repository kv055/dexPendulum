# Rules for coding agents

These rules apply to the whole repository. A folder can add its own, such as
`dexUnifiedApi/AGENTS.md` for database migrations.

## One behaviour, one implementation

DEXes and exchanges differ in how you ask them something and how they answer.
What the program does with the answer is the same for all of them.

- Before you write logic for one DEX or exchange, search for code that already
  does the same for another one. Extend that code. Never copy it.
- Only `dexTakerController/internal/tradeflow/exchange_steps.go` buys BTC for a
  trade, hedges it and sends it out. A new DEX or exchange uses these steps and
  never gets its own. For trades without a hedge, `refill.go` only decides how
  much to buy and when. A DEX just calls `startRefill` once it has our BTC.
- Only `dexTakerController/internal/healthcheck/ended_sale.go` decides about the
  hedge when a DEX cancels or disputes a trade. A new DEX only reports how its trade
  stands and whether the BTC came back.
- The rules are in `dexTakerController/docs/exchange-rules.md`. To change one,
  change the document first, then the shared test, then the code.
- `TestExchangeRules`, `TestRefillRules`, `TestReturnedBTC` and `TestEndedSale`
  run every case for every DEX and exchange. Add a new one there before you connect it.
- If one DEX or exchange really has to behave differently, ask the user first and
  write the reason into the rules.
