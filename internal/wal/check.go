package wal

import (
	"errors"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Field numbers on the way from Entry to the result in its ReportCheck.
const (
	reportCheckField = 27
	checkResultField = 2
)

// checkReportCheck returns an error unless r makes a valid check result record
// and its reporter is the actor of e. It doesn't check that the repository has
// the commit or that the actor may report.
func checkReportCheck(e *margitv1.Entry, r *margitv1.ReportCheck) error {
	c := r.GetResult()
	if _, err := reviewindex.CheckResultRecord(r.GetCommit(), e.GetSeq(), c); err != nil {
		return err
	}
	switch {
	case c.GetReporterSubject() != e.GetActor():
		return errors.New("the reporter isn't the entry's actor")
	case c.GetTokenId() != e.GetActorTokenId():
		return errors.New("the token isn't the one of the entry's actor")
	case e.GetActorAccountId() != "":
		return errors.New("the reporter has a human account")
	}
	return nil
}

// checkStoredReport returns an error if a check result in the encoded entry b
// has a state that decoding would cut to 32 bits, or if the report or its result
// has another wire type. Decoding would hide each of these.
func checkStoredReport(b []byte) error {
	return eachField(b, reviewindex.CheckStoredState, reportCheckField, checkResultField)
}
