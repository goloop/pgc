// Package pgwire implements PostgreSQL protocol 3.0 for the compiler,
// migration engine and SQL driver. A connection has one owner at a time.
// A stream keeps that ownership through the final ReadyForQuery or Close.
// Only Cancel and Abort may be called concurrently with an exchange.
package pgwire
