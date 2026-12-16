package pwmfan

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.viam.com/rdk/components/board"
)

// fakePin records SetPWM calls. Embedding board.GPIOPin satisfies the interface; methods the
// tests do not use panic if called.
type fakePin struct {
	board.GPIOPin
	dutyCycles []float64
	setPWMErr  error
}

func (p *fakePin) SetPWM(ctx context.Context, dutyCyclePct float64, extra map[string]interface{}) error {
	p.dutyCycles = append(p.dutyCycles, dutyCyclePct)
	return p.setPWMErr
}

func TestCloseStopsGPIOPWM(t *testing.T) {
	ctx := context.Background()
	pin := &fakePin{}
	f := &fan{pin: pin}

	assert.NoError(t, f.SetSpeed(ctx, 0.5))
	assert.NoError(t, f.Close(ctx))
	assert.Equal(t, []float64{0.5, 0}, pin.dutyCycles)
}

func TestCloseReturnsPWMError(t *testing.T) {
	f := &fan{pin: &fakePin{setPWMErr: errors.New("board unavailable")}}
	assert.Error(t, f.Close(context.Background()))
}
