Write a small Go package called `roman`, in two files in your working directory.

`roman.go` has two functions:

- `ToRoman(n int) (string, error)` turns 1 to 3999 into a Roman numeral, and
  returns an error for anything else.
- `FromRoman(s string) (int, error)` turns a Roman numeral back into a number.
  It accepts only the canonical form: `IV`, never `IIII`; `XC`, never `LXL` or
  `IC`; upper case only. Anything else is an error that says what is wrong.

`roman_test.go` has table-driven tests for both functions, including the
numerals they must refuse, and a test that every number from 1 to 3999 survives
`FromRoman(ToRoman(n))`.

Use only the standard library. When you are done, reply with a few lines on the
rules `FromRoman` enforces and anything you were unsure of.
