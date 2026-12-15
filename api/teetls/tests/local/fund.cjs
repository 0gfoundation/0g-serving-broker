const { JsonRpcProvider, Contract, parseEther } = require('/app/node_modules/ethers');
async function main() {
  const rpc = new JsonRpcProvider('http://127.0.0.1:8545');
  if ((await rpc.getNetwork()).chainId !== 31337n) throw Error('local test only');
  const owner = await rpc.getSigner(0), provider = (await rpc.getSigner(1)).address;
  const user = await rpc.getSigner(2);
  const contract = (name, path, signer) => new Contract(
    require('/app/deployments/localhost/'+name+'.json').address,
    require('/app/artifacts/contracts/'+path+'.json').abi,signer);
  const inference = contract('InferenceServing_v1.0','inference/InferenceServing.sol/InferenceServing',owner);
  const ledger = contract('LedgerManager','ledger/LedgerManager.sol/LedgerManager',user);
  if (!process.argv.includes('--check')) {
    await (await inference.acknowledgeTEESignerByOwner(provider)).wait();
    if (process.argv.includes("--ack")) return;
    await (await ledger.addLedger('',{value:parseEther('10')})).wait();
    await (await ledger.transferFund(provider,'inference-v1.0',parseEther('5'))).wait();
  }
  const account = await inference.getAccount(user.address,provider);
  console.log('balance',account.balance,'ack',account.acknowledged,'signer',(await inference.getService(provider)).teeSignerAddress);
  if (!account.acknowledged) throw Error('unacknowledged');
}
main().catch(e=>{console.error(e.shortMessage || e.message);process.exitCode=1});
