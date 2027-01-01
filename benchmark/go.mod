module github.com/golang-io/graph/benchmark

go 1.27

require (
	github.com/go-sql-driver/mysql v1.9.3
	github.com/golang-io/graph v0.0.0
	github.com/golang-io/graph/test v0.0.0
	gorm.io/driver/mysql v1.6.0
	gorm.io/gorm v1.31.2
)

require (
	filippo.io/edwards25519 v1.1.0 // indirect
	github.com/expr-lang/expr v1.18.2 // indirect
	github.com/google/jsonschema-go v0.4.4 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/golang-io/graph => ..

replace github.com/golang-io/graph/test => ../test
