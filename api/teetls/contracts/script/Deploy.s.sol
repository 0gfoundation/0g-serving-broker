// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import {TeeTLSVendorRegistry} from "../src/TeeTLSVendorRegistry.sol";

interface VmDeploy {
    function envAddress(string calldata key) external view returns (address);
    function envUint(string calldata key) external view returns (uint256);
    function startBroadcast() external;
    function stopBroadcast() external;
}

contract Deploy {
    VmDeploy private constant vm = VmDeploy(address(uint160(uint256(keccak256("hevm cheat code")))));

    function run() external returns (TeeTLSVendorRegistry registry) {
        require(block.chainid == vm.envUint("EXPECTED_CHAIN_ID"), "unexpected chain");
        address publisher = vm.envAddress("PUBLISHER");
        address guardian = vm.envAddress("GUARDIAN");
        vm.startBroadcast();
        registry = new TeeTLSVendorRegistry(publisher, guardian);
        vm.stopBroadcast();
    }
}
