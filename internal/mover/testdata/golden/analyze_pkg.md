# analyze .

demo — 2 files, 33 lines, 11 decls (5 exported, 6 unexported)

## Declarations

### model.go

model.go, type App struct  @5,7  refs:Store
model.go, method (App) Init() string  @9,9  refs:App.greet
model.go, method (App) greet() string  @11,11  uses:fmt
model.go, func newApp(*Store) *App  @13,13  refs:Store,App
model.go, func alpha()  @15,15  refs:beta

### store.go

store.go, type Store struct  @7,7
store.go, func beta()  @9,9  refs:alpha
store.go, var prefix  @11,11  uses:strings
store.go, const A  @14,14  iota-group:A,B
store.go, const B  @15,15  iota-group:A,B
store.go, func init()  @18,18  refs:prefix

## Receivers

App  Init greet (2)

## Constraints

iota   store.go A,B @13,16  splitting the const block changes iota values
init   store.go init @18,18  runs in file+source order; moving reorders package init
build  store.go //go:build linux @1  whole file carries this constraint; any sink must carry it too

## Cycles (cannot be separated)

alpha ↔ beta
