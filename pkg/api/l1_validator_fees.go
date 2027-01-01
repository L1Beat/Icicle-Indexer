package api

import (
	"context"

	"icicle/pkg/l1fees"
)

// l1Validators returns all L1 validators of the primary P-Chain with their fees.
func (s *Server) l1Validators(ctx context.Context) ([]l1fees.Validator, error) {
	v, err := s.burnCache.get(ctx, "l1-validators", func(ctx context.Context) (interface{}, error) {
		return l1fees.Load(ctx, s.conn, 0)
	})
	if err != nil {
		return nil, err
	}
	return v.([]l1fees.Validator), nil
}

// l1ValidatorFeesBurned is the all-time L1 validator fee burn in nAVAX.
func (s *Server) l1ValidatorFeesBurned(ctx context.Context) (uint64, error) {
	validators, err := s.l1Validators(ctx)
	var total uint64
	for _, v := range validators {
		total += v.Fees()
	}
	return total, err
}
