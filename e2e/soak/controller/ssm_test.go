package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSSM struct {
	value  *string
	getErr error
	put    *ssm.PutParameterInput
}

func (f *fakeSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: f.value}}, nil
}

func (f *fakeSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f.put = in
	return &ssm.PutParameterOutput{}, nil
}

func TestSSMStoreGet(t *testing.T) {
	v, ok, err := SSMStore{API: &fakeSSM{value: aws.String(`{"release_id":"evt-1"}`)}}.Get(context.Background(), requestParam)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, `{"release_id":"evt-1"}`, v)
}

func TestSSMStoreGetMissingParameter(t *testing.T) {
	_, ok, err := SSMStore{API: &fakeSSM{getErr: &ssmtypes.ParameterNotFound{}}}.Get(context.Background(), requestParam)
	require.NoError(t, err, "a missing parameter means no request yet")
	assert.False(t, ok)
}

func TestSSMStoreGetPassesOtherErrorsThrough(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	_, ok, err := SSMStore{API: &fakeSSM{getErr: denied}}.Get(context.Background(), requestParam)
	assert.ErrorIs(t, err, denied)
	assert.False(t, ok)
}

func TestSSMStorePutOverwritesWithIntelligentTiering(t *testing.T) {
	api := &fakeSSM{}
	require.NoError(t, SSMStore{API: api}.Put(context.Background(), resultParam, "{}"))
	require.NotNil(t, api.put)
	assert.Equal(t, resultParam, aws.ToString(api.put.Name))
	assert.True(t, aws.ToBool(api.put.Overwrite))
	assert.Equal(t, ssmtypes.ParameterTierIntelligentTiering, api.put.Tier)
}
