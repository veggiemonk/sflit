# analyze app.go

demo — 34 lines, 11 decls (5 exported, 6 unexported)

## Declarations

app.go, type App struct  @11,13
app.go, method (App) Init() string  @15,15  refs:App.greet
app.go, method (App) Update() App  @17,17  refs:App.handleKey
app.go, method (App) handleKey()  @19,19  refs:App.Update
app.go, method (App) greet() string  @21,21  uses:fmt
app.go, func newApp(string) App  @23,23  refs:App
app.go, type keyMap struct  @25,25
app.go, var prefix  @27,27  uses:strings
app.go, const A  @30,30  iota-group:A,B
app.go, const B  @31,31  iota-group:A,B
app.go, func init()  @34,34  uses:fmt  refs:prefix

## Receivers

App  Init Update handleKey greet (4)

## Constraints

iota   A,B @29,32  splitting the const block changes iota values
init   init @34,34  runs in file+source order; moving reorders package init
build  //go:build linux @1  whole file carries this constraint; any sink must carry it too

## Cycles (cannot be separated)

App.Update ↔ App.handleKey
