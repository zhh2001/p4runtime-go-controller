package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zhh2001/p4runtime-go-controller/v2/internal/resourceindex"
	"github.com/zhh2001/p4runtime-go-controller/v2/pipeline"
	"github.com/zhh2001/p4runtime-go-controller/v2/register"
)

func newRegisterCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "register", Short: "Inspect P4 register arrays"}
	var name, path string
	var index int64
	read := &cobra.Command{
		Use:   "read",
		Short: "Read one register cell or the entire array",
		Example: "  p4ctl register read --name state --index 0\n" +
			"  p4ctl register read --name state",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if index < -1 {
				return fmt.Errorf("--index must be -1 or non-negative, got %d", index)
			}
			if cmd.Flags().Changed("p4info") && path == "" {
				return fmt.Errorf("--p4info path must not be empty")
			}
			return readRegister(cmd, path, name, index)
		},
	}
	read.Flags().StringVar(&name, "name", "", "register name or alias (required)")
	read.Flags().StringVar(&path, "p4info", "", "path to P4Info text proto (default: fetch from target)")
	read.Flags().Int64Var(&index, "index", -1, "register index (-1 for all cells)")
	cmd.AddCommand(read)
	return cmd
}

func readRegister(cmd *cobra.Command, path, name string, index int64) error {
	var p *pipeline.Pipeline
	var def *pipeline.RegisterDef
	var err error
	if path != "" {
		p, err = readPipeline(path)
		if err != nil {
			return err
		}
		def, err = lookupRegister(p, name, index)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
	defer cancel()
	c, err := dialClient(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if p == nil {
		p, err = c.GetPipeline(ctx)
		if err != nil {
			return fmt.Errorf("get P4Info from target: %w", err)
		}
		def, err = lookupRegister(p, name, index)
		if err != nil {
			return err
		}
	}
	reader, err := register.NewReader(c, p)
	if err != nil {
		return err
	}
	entries, err := reader.Read(ctx, name, index)
	if err != nil {
		return err
	}
	return printRegister(cmd, p, def, index, entries)
}

func lookupRegister(p *pipeline.Pipeline, name string, index int64) (*pipeline.RegisterDef, error) {
	def, ok := p.Register(name)
	if !ok {
		return nil, fmt.Errorf("register %q not in pipeline", name)
	}
	if err := resourceindex.Validate(index, int64(def.Size), def.Raw().GetIndexTypeName().GetName(), true); err != nil {
		return nil, fmt.Errorf("register %q: %w", name, err)
	}
	return def, nil
}

type registerOutput struct {
	Name  string `json:"name"`
	ID    uint32 `json:"id"`
	Index int64  `json:"index,string"`
	Value any    `json:"value"`
}

func printRegister(cmd *cobra.Command, p *pipeline.Pipeline, def *pipeline.RegisterDef, index int64, entries []*p4v1.RegisterEntry) error {
	raw := def.Raw()
	integer, err := registerIntegerType(p, raw.GetTypeSpec())
	if err != nil {
		return err
	}
	rows := make([]registerOutput, 0, len(entries))
	for _, e := range entries {
		if e.GetRegisterId() != def.ID || e.GetIndex() == nil {
			return fmt.Errorf("expected register %q (id %d) with an index, got id %d and index %v", def.Name, def.ID, e.GetRegisterId(), e.GetIndex())
		}
		i := e.Index.Index
		if err := resourceindex.Validate(i, int64(def.Size), raw.GetIndexTypeName().GetName(), false); err != nil {
			return fmt.Errorf("register %q response: %w", def.Name, err)
		}
		if index != -1 && i != index {
			return fmt.Errorf("expected %s[%d], got index %d", def.Name, index, i)
		}
		value, err := registerValue(integer, e.GetData())
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", def.Name, i, err)
		}
		rows = append(rows, registerOutput{def.Name, def.ID, i, value})
	}
	if structuredOutput() {
		return writeStructuredOutput(cmd, rows)
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s[%d]: %s\n", row.Name, row.Index, row.Value); err != nil {
			return err
		}
	}
	return nil
}

type registerInteger struct {
	width  int32
	signed bool
}

// Resolve named integer types once per array. Other values retain their P4Data representation.
func registerIntegerType(p *pipeline.Pipeline, spec *p4configv1.P4DataTypeSpec) (*registerInteger, error) {
	if spec.GetNewType() != nil {
		types := p.Info().GetTypeInfo().GetNewTypes()
		for depth := 0; spec.GetNewType() != nil; depth++ {
			name := spec.GetNewType().GetName()
			decl := types[name]
			if decl == nil || depth >= len(types) {
				return nil, fmt.Errorf("unknown or recursive register type %q", name)
			}
			if translated := decl.GetTranslatedType(); translated != nil {
				if translated.GetSdnBitwidth() > 0 {
					return &registerInteger{width: translated.GetSdnBitwidth()}, nil
				}
				return nil, nil
			}
			spec = decl.GetOriginalType()
		}
	}
	bits := spec.GetBitstring()
	if bits.GetBit() != nil {
		return &registerInteger{width: bits.GetBit().GetBitwidth()}, nil
	}
	if bits.GetInt() != nil {
		return &registerInteger{width: bits.GetInt().GetBitwidth(), signed: true}, nil
	}
	return nil, nil
}

func registerValue(integer *registerInteger, data *p4v1.P4Data) (any, error) {
	if data.GetData() == nil {
		return nil, fmt.Errorf("missing register value")
	}
	if integer == nil {
		raw, err := protojson.Marshal(data)
		return json.RawMessage(raw), err
	}
	b := data.GetBitstring()
	if len(b) == 0 {
		return nil, fmt.Errorf("expected a nonempty P4Data.bitstring")
	}
	n := new(big.Int).SetBytes(b)
	if integer.signed && b[0]&0x80 != 0 {
		// P4Runtime sign-extends to the encoded byte length, even for int<9>.
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b))*8))
	}
	required := n.BitLen()
	if integer.signed {
		if n.Sign() < 0 {
			required = new(big.Int).Not(n).BitLen()
		}
		required++
	}
	if required > int(integer.width) {
		return nil, fmt.Errorf("register value exceeds %d-bit width", integer.width)
	}
	return n.String(), nil
}
