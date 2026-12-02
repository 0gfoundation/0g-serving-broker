package chain

import (
	"context"
	"fmt"
	"math/big"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// EthereumClient wraps the client and the BlockChain network to interact with an EVM based Blockchain
type EthereumClient struct {
	Client   *ethclient.Client
	Network  BlockchainNetwork
	GasPrice string
	logger   log.Logger
}

// NewEthereumClient returns an instantiated instance of the Ethereum client that has connected to the server
func NewEthereumClient(network BlockchainNetwork, gasPrice string, logger log.Logger) (*EthereumClient, error) {
	cl, err := ethclient.Dial(network.URL())
	if err != nil {
		return nil, err
	}

	return &EthereumClient{
		Client:   cl,
		Network:  network,
		GasPrice: gasPrice,
		logger:   logger,
	}, nil
}

// TransactionCallMessage returns a filled Ethereum CallMsg object with suggest gas price and limit
func (e *EthereumClient) TransactionCallMessage(
	from BlockchainWallet,
	to common.Address,
	value *big.Int,
	data []byte,
) (*ethereum.CallMsg, error) {
	return e.transactionCallMessage(context.Background(), from, to, value, data)
}

func (e *EthereumClient) transactionCallMessage(ctx context.Context, from BlockchainWallet, to common.Address, value *big.Int, data []byte) (*ethereum.CallMsg, error) {
	var gasPrice *big.Int
	var err error
	gasPrice, err = e.Client.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}
	e.logger.Infof("Suggested Gas Price: %s", gasPrice.String())
	if e.GasPrice != "" {
		GasPriceConfig, ok := new(big.Int).SetString(e.GasPrice, 10)
		if !ok {
			return nil, fmt.Errorf("invalid gas price: %s", e.GasPrice)
		}
		e.logger.Infof("Config Gas Price: %s", GasPriceConfig.String())
		if gasPrice != nil && GasPriceConfig.Cmp(gasPrice) == 1 {
			gasPrice = GasPriceConfig
		}
	}
	e.logger.Infof("Final Gas Price: %s", gasPrice.String())
	msg := ethereum.CallMsg{
		From:     common.HexToAddress(from.Address()),
		To:       &to,
		GasPrice: gasPrice,
		Value:    value,
		Data:     data,
	}
	msg.Gas = e.Network.Config().TransactionLimit + e.Network.Config().GasEstimationBuffer
	e.logger.Debugf("Gas Limit: %d, Limit + Buffer: %d", e.Network.Config().TransactionLimit, msg.Gas)
	return &msg, nil
}

// TransactionOpts return the base binding transaction options to create a new valid tx for contract deployment
func (e *EthereumClient) TransactionOpts(
	from BlockchainWallet,
	to common.Address,
	value *big.Int,
	data []byte,
) (*bind.TransactOpts, error) {
	return e.TransactionOptsContext(context.Background(), from, to, value, data)
}

func (e *EthereumClient) TransactionOptsContext(ctx context.Context, from BlockchainWallet, to common.Address, value *big.Int, data []byte) (*bind.TransactOpts, error) {
	callMsg, err := e.transactionCallMessage(ctx, from, to, value, data)
	if err != nil {
		return nil, err
	}
	nonce, err := e.Client.PendingNonceAt(ctx, common.HexToAddress(from.Address()))
	if err != nil {
		return nil, err
	}

	// Log nonce information for debugging
	e.logger.Infof("Preparing transaction - Address: %s, Nonce: %d", from.Address(), nonce)

	privateKey, err := crypto.HexToECDSA(from.PrivateKey())
	if err != nil {
		return nil, fmt.Errorf("invalid private key: %v", err)
	}
	opts, err := bind.NewKeyedTransactorWithChainID(privateKey, e.Network.ChainID())
	if err != nil {
		return nil, err
	}
	opts.From = callMsg.From
	opts.Nonce = big.NewInt(int64(nonce))
	opts.Value = value
	opts.GasPrice = callMsg.GasPrice
	opts.GasLimit = callMsg.Gas
	opts.Context = ctx

	return opts, nil
}
